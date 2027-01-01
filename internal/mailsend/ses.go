package mailsend

import (
	"context"
	"errors"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/smithy-go"
	"github.com/supatype/server/internal/auth/mailer/sesclient"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/outbound"
)

// sesSender sends through SES, which has no idempotency key: an attempt whose answer is lost is
// retried and can arrive twice.
type sesSender struct {
	client  *sesclient.Client
	secrets []string
	options []func(*sesv2.Options)
}

// sesLimits are the codes SES can send with a 4xx status for a failure that passes.
var sesLimits = map[string]bool{
	"Throttling": true, "ThrottlingException": true, "TooManyRequestsException": true, "LimitExceededException": true,
}

func sesFromConfig(cfg *conf.GlobalConfiguration) Sender {
	creds := sesclient.Credentials{
		AccessKeyID:     cfg.Mailer.SESAccessKeyID,
		SecretAccessKey: cfg.Mailer.SESSecretAccessKey,
		Region:          cfg.Mailer.SESRegion,
	}
	halfKey := (creds.AccessKeyID == "") != (creds.SecretAccessKey == "")
	if cfg.Mailer.SESFrom == "" || halfKey {
		return checked{unavailable{}}
	}
	client, err := sesclient.New(context.Background(), cfg.Mailer.SESFrom, creds)
	if err != nil || !client.HasRegion() {
		return checked{unavailable{}}
	}
	return checked{&sesSender{
		client:  client,
		secrets: []string{creds.SecretAccessKey, creds.AccessKeyID},
		// One call is one attempt: the SDK's own retries could send the email again.
		options: []func(*sesv2.Options){func(o *sesv2.Options) { o.RetryMaxAttempts = 1 }},
	}}
}

func (s *sesSender) Send(ctx context.Context, m Message) Result {
	id, err := s.client.Send(ctx, m.To, m.Subject, m.HTML, m.Text, s.options...)
	if err != nil {
		return s.classify(ctx, err)
	}
	return Result{Outcome: outbound.Delivered, ProviderID: id}
}

func (s *sesSender) classify(ctx context.Context, err error) Result {
	var response *awshttp.ResponseError
	// A call that got no answer can still come back as a response error, with no status.
	if !errors.As(err, &response) || response.HTTPStatusCode() == 0 {
		return retry(unanswered(ctx, err, "the mail provider"))
	}
	var code, message string
	var api smithy.APIError
	if errors.As(err, &api) {
		code, message = api.ErrorCode(), api.ErrorMessage()
	}
	header := response.Response.Header
	base := outbound.Classify(response.HTTPStatusCode(), header, time.Now())
	res := Result{Outcome: base.Outcome}
	if sesLimits[code] {
		res.Outcome = outbound.Retry
	}
	switch res.Outcome {
	case outbound.Delivered:
		// A success status with an answer the SDK could not read.
		return res
	case outbound.Retry:
		res.RetryAfter = outbound.ParseRetryAfter(header.Get("Retry-After"), time.Now())
	}
	res.Reason = answered("the mail provider refused with "+code, message, s.secrets)
	return res
}
