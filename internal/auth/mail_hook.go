package auth

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	mail "github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

// invokeSendEmailHook hands an already counted email to the send-email hook.
func (a *API) invokeSendEmailHook(r *http.Request, tx *storage.Connection, u *models.User, emailData mail.EmailData) error {
	input := v0hooks.NewSendEmailInput(r, u, emailData)
	key, err := a.hookSendKey(input)
	if err != nil {
		return apierrors.NewInternalServerError("Error preparing send email hook").WithInternalError(err)
	}
	a.limiterOpts.prepaidEmail.add(key, time.Now())

	output := v0hooks.SendEmailOutput{}
	return a.hooksMgr.InvokeHook(tx, r, input, &output)
}

func inboundEmailParams(ed mail.EmailData) sendEmailParams {
	params := sendEmailParams{
		emailActionType: ed.EmailActionType,
		otp:             ed.Token,
		otpNew:          ed.TokenNew,
		oldEmail:        ed.OldEmail,
		oldPhone:        ed.OldPhone,
		provider:        ed.Provider,
		factorType:      ed.FactorType,
	}
	// Insecure email-change path only carries a single OTP on the wire (see sendEmail hook branch).
	if ed.EmailActionType == mail.EmailChangeVerification && ed.TokenNew == "" {
		params.otpNew = ed.Token
	}
	return params
}

// chargeInboundSend counts an email arriving at the receiver, unless it was
// already counted when this server handed it to the hook.
func (a *API) chargeInboundSend(r *http.Request, in *v0hooks.SendEmailInput) error {
	key, err := a.hookSendKey(in)
	if err != nil {
		return apierrors.NewInternalServerError("Error reading send email payload").WithInternalError(err)
	}
	if a.limiterOpts.prepaidEmail.take(key, time.Now()) {
		return nil
	}
	return sendEmailError(a.takeEmailSendAllowance(r), "Error sending email")
}

func inboundExternalURL(siteURL string) (*url.URL, error) {
	if strings.TrimSpace(siteURL) == "" {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", "missing email_data.site_url")
	}
	ext, err := url.Parse(siteURL)
	if err != nil || ext.Scheme == "" || ext.Host == "" {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", "invalid email_data.site_url")
	}
	return ext, nil
}

// applyTokenHashes restores the one-time tokens that the links are built from.
// They are not part of the user's JSON; the payload carries them as hashes.
func applyTokenHashes(u *models.User, ed mail.EmailData) {
	switch ed.EmailActionType {
	case mail.SignupVerification, mail.InviteVerification:
		u.ConfirmationToken = ed.TokenHash
	case mail.RecoveryVerification, mail.MagicLinkVerification:
		u.RecoveryToken = ed.TokenHash
	case mail.EmailChangeVerification:
		// TokenHash belongs to the new address and TokenHashNew to the current
		// one (see the sendEmail hook branch).
		u.EmailChangeTokenNew = ed.TokenHash
		u.EmailChangeTokenCurrent = ed.TokenHashNew
	}
}

// DeliverInboundSendEmailHook performs templated delivery for a verified send-email hook payload
// (same templates, authorized address list and send limit as the non-hook path).
// Caller must validate the Standard Webhooks signature first.
func (a *API) DeliverInboundSendEmailHook(r *http.Request, in *v0hooks.SendEmailInput) error {
	if in == nil || in.User == nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", "missing user in hook payload")
	}
	ext, err := inboundExternalURL(in.EmailData.SiteURL)
	if err != nil {
		return err
	}
	params := inboundEmailParams(in.EmailData)
	if err := a.requireAuthorizedRecipients(in.User, params); err != nil {
		return err
	}
	if err := a.chargeInboundSend(r, in); err != nil {
		return err
	}

	applyTokenHashes(in.User, in.EmailData)

	ctx := withExternalHost(r.Context(), ext)
	return a.deliverTemplatedEmailSwitch(ctx, r.WithContext(ctx), in.User, in.EmailData.RedirectTo, ext, params.otp, params)
}

// SendEmailHook is the send-email hook as this API is configured.
func (a *API) SendEmailHook() conf.ExtensibilityPointConfiguration {
	return a.config.Hook.SendEmail
}
