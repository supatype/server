package auth

import (
	"regexp"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

const (
	PKCEPrefix                    = "pkce_"
	MinCodeChallengeLength        = 43
	MaxCodeChallengeLength        = 128
	InvalidPKCEParamsErrorMessage = "PKCE flow requires code_challenge_method and code_challenge"
	// InvalidPKCEMethodErrorMessage answers a code_challenge_method other than S256.
	InvalidPKCEMethodErrorMessage = "code_challenge_method must be 'S256'"
)

var codeChallengePattern = regexp.MustCompile("^[a-zA-Z._~0-9-]+$")

func isValidCodeChallenge(codeChallenge string) (bool, error) {
	// See RFC 7636 Section 4.2: https://www.rfc-editor.org/rfc/rfc7636#section-4.2
	switch codeChallengeLength := len(codeChallenge); {
	case codeChallengeLength < MinCodeChallengeLength, codeChallengeLength > MaxCodeChallengeLength:
		return false, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "code challenge has to be between %v and %v characters", MinCodeChallengeLength, MaxCodeChallengeLength)
	case !codeChallengePattern.MatchString(codeChallenge):
		return false, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "code challenge can only contain alphanumeric characters, hyphens, periods, underscores and tildes")
	default:
		return true, nil
	}
}

func addFlowPrefixToToken(token string, flowType models.FlowType) string {
	if isPKCEFlow(flowType) {
		return flowType.String() + "_" + token
	} else if isImplicitFlow(flowType) {
		return token
	}
	return token
}

// lockFlowStateOf locks the flow state an emailed link of user belongs to. Nil, with no error, when
// there is none. The flow state is locked before its user, here and where its code is redeemed.
func lockFlowStateOf(tx *storage.Connection, user *models.User, authenticationMethod models.AuthenticationMethod) (*models.FlowState, error) {
	flowState, err := models.FindFlowStateByUserID(tx, user.ID.String(), authenticationMethod)
	if err == nil {
		flowState, err = models.LockFlowState(tx, flowState.ID)
	}
	if models.IsNotFoundError(err) {
		return nil, nil
	} else if err != nil {
		return nil, apierrors.NewInternalServerError("Error loading flow state").WithInternalError(err)
	}
	return flowState, nil
}

// issueAuthCode gives out the code of a flow state that lockFlowStateOf answered with.
func issueAuthCode(tx *storage.Connection, flowState *models.FlowState) (string, error) {
	if flowState == nil {
		return "", apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeFlowStateNotFound, "No valid flow state found for user.")
	}
	if !flowState.IsPKCE() {
		return "", apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeFlowStateNotFound, "Flow state does not have an auth code (not a PKCE flow).")
	}
	if err := flowState.RecordAuthCodeIssuedAtTime(tx); err != nil {
		return "", err
	}

	return *flowState.AuthCode, nil
}

// claimFlowState locks the flow state a provider sign-in is finishing and refuses one that
// has been finished already.
func claimFlowState(tx *storage.Connection, id uuid.UUID) (*models.FlowState, error) {
	flowState, err := models.LockFlowState(tx, id)
	if models.IsNotFoundError(err) {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeBadOAuthState, "OAuth state not found or expired")
	} else if err != nil {
		return nil, apierrors.NewInternalServerError("Error loading flow state").WithInternalError(err)
	}
	if flowState.UserID != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeFlowStateAlreadyUsed, "State has already been used")
	}
	return flowState, nil
}

func isPKCEFlow(flowType models.FlowType) bool {
	return flowType == models.PKCEFlow
}

func isImplicitFlow(flowType models.FlowType) bool {
	return flowType == models.ImplicitFlow
}

// checkCodeChallengeMethod refuses a named method other than S256. An empty one is left to the
// caller, which knows whether a challenge came with it.
func checkCodeChallengeMethod(codeChallengeMethod string) error {
	if codeChallengeMethod == "" {
		return nil
	}
	if _, err := models.ParseCodeChallengeMethod(codeChallengeMethod); err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, InvalidPKCEMethodErrorMessage)
	}
	return nil
}

func validatePKCEParams(codeChallengeMethod, codeChallenge string) error {
	if err := checkCodeChallengeMethod(codeChallengeMethod); err != nil {
		return err
	}
	switch true {
	case (codeChallenge == "") != (codeChallengeMethod == ""):
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, InvalidPKCEParamsErrorMessage)
	case codeChallenge != "":
		if valid, err := isValidCodeChallenge(codeChallenge); !valid {
			return err
		}
	default:
		// if both params are empty, just return nil
		return nil
	}
	return nil
}

func getFlowFromChallenge(codeChallenge string) models.FlowType {
	if codeChallenge != "" {
		return models.PKCEFlow
	} else {
		return models.ImplicitFlow
	}
}

func generateFlowState(tx *storage.Connection, providerType string, authenticationMethod models.AuthenticationMethod, codeChallengeMethod string, codeChallenge string, userID *uuid.UUID) (*models.FlowState, error) {
	flowState, err := models.NewFlowState(models.FlowStateParams{
		ProviderType:         providerType,
		AuthenticationMethod: authenticationMethod,
		CodeChallenge:        codeChallenge,
		CodeChallengeMethod:  codeChallengeMethod,
		UserID:               userID,
	})
	if err != nil {
		return nil, err
	}
	if err := tx.Create(flowState); err != nil {
		return nil, err
	}
	return flowState, nil
}
