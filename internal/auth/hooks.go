package auth

import (
	"net/http"
	"strings"

	"github.com/fatih/structs"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
)

func (a *API) triggerAfterUserCreated(
	r *http.Request,
	conn *storage.Connection,
	user *models.User,
) error {
	if !a.hooksMgr.Enabled(v0hooks.AfterUserCreated) {
		return nil
	}

	// We still check tx because we want to make sure we aren't calling this
	// trigger in code paths that haven't actually created the user yet.
	if err := checkTX(conn); err != nil {
		return err
	}

	req := v0hooks.NewAfterUserCreatedInput(r, user)
	res := new(v0hooks.AfterUserCreatedOutput)
	return a.hooksMgr.InvokeHook(conn, r, req, res)
}

// afterAccountTransaction runs the after-user-created hook when a provider
// sign-in's transaction created the account, and returns what the request is to
// answer. txErr is the transaction's own error: one that was committed along
// with the account, such as an email that still has to be confirmed, does not
// stop the hook, and is the answer after it.
func (a *API) afterAccountTransaction(r *http.Request, conn *storage.Connection, user *models.User, created bool, txErr error) error {
	if _, committed := txErr.(*storage.CommitWithError); txErr != nil && !committed {
		return txErr
	}
	if created {
		if err := a.triggerAfterUserCreated(r, conn, user); err != nil {
			return err
		}
	}
	return txErr
}

func (a *API) triggerBeforeUserCreated(
	r *http.Request,
	db *storage.Connection,
	user *models.User,
) error {
	if !a.hooksMgr.Enabled(v0hooks.BeforeUserCreated) {
		return nil
	}
	if err := checkTX(db); err != nil {
		return err
	}

	req := v0hooks.NewBeforeUserCreatedInput(r, user)
	res := new(v0hooks.BeforeUserCreatedOutput)
	return a.hooksMgr.InvokeHook(db, r, req, res)
}

func (a *API) triggerBeforeUserCreatedExternal(
	r *http.Request,
	db *storage.Connection,
	userData *provider.UserProvidedData,
	providerType string,
) error {
	if !a.hooksMgr.Enabled(v0hooks.BeforeUserCreated) {
		return nil
	}
	if err := checkTX(db); err != nil {
		return err
	}

	ctx := r.Context()
	aud := a.requestAud(ctx, r)
	config := a.config

	var identityData map[string]interface{}
	if userData.Metadata != nil {
		identityData = structs.Map(userData.Metadata)
	}

	var (
		err      error
		decision models.AccountLinkingResult
	)
	err = db.Transaction(func(tx *storage.Connection) error {
		decision, err = models.DetermineAccountLinking(
			tx, config, userData.Emails, aud,
			providerType, userData.Metadata.Subject, userData.SSODomainVerified)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}

	if decision.Decision != models.CreateAccount {
		return nil
	}
	if config.DisableSignup {
		return apierrors.NewUnprocessableEntityError(
			apierrors.ErrorCodeSignupDisabled,
			"Signups not allowed for this instance")
	}

	params := &SignupParams{
		Provider: providerType,
		Email:    decision.CandidateEmail.Email,
		Aud:      aud,
		Data:     identityData,
	}

	isSSOUser := false
	if strings.HasPrefix(decision.LinkingDomain, "sso:") {
		isSSOUser = true
	}

	user, err := params.ToUserModel(isSSOUser)
	if err != nil {
		return err
	}
	return a.triggerBeforeUserCreated(r, db, user)
}

func checkTX(conn *storage.Connection) error {
	if conn.TX != nil {
		return apierrors.NewInternalServerError(
			"unable to trigger hooks during transaction")
	}
	return nil
}
