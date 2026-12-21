// AWS workload identity supplies short-lived credentials to the production tunnel control plane.
package runtimeconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/openai/openai-go/v3/auth"

	"github.com/openai/tunnel-client/pkg/tlsconfig"
	"github.com/openai/tunnel-client/pkg/transport"
)

type awsSubjectToken struct {
	policy   tlsconfig.Policy
	observer *transport.TLSObserver
}

func (awsSubjectToken) TokenType() auth.SubjectTokenType { return auth.SubjectTokenTypeJWT }

func (s awsSubjectToken) GetToken(ctx context.Context, _ auth.HTTPDoer) (string, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return "", err
	}
	// Configure just the STS client after AWS resolves its CA bundle and
	// regional defaults. Credential providers own their own transports.
	client := sts.NewFromConfig(cfg, func(opts *sts.Options) {
		if s.policy.MinVersion == 0 {
			return
		}
		base, ok := opts.HTTPClient.(*awshttp.BuildableClient)
		if !ok {
			err = errors.New("cannot enforce TLS minimum on the AWS STS client")
			return
		}
		opts.HTTPClient = base.WithTransportOptions(func(tr *http.Transport) {
			err = transport.ConfigureTLSPolicy(tr, s.policy, false)
		})
	})
	if err != nil {
		return "", err
	}
	out, err := client.GetWebIdentityToken(s.observer.WithContext(ctx), &sts.GetWebIdentityTokenInput{
		Audience:         []string{DefaultControlPlaneBaseURL + "/v1"},
		SigningAlgorithm: aws.String("RS256"),
		DurationSeconds:  aws.Int32(300),
	})
	if err != nil {
		return "", err
	}
	if aws.ToString(out.WebIdentityToken) == "" {
		return "", errors.New("STS returned an empty subject token")
	}
	return *out.WebIdentityToken, nil
}

func controlPlaneTokenProvider(apiKey, providerID, serviceAccountID string, baseURL *url.URL, policy tlsconfig.Policy) (func(context.Context) (string, error), error) {
	if providerID == "" && serviceAccountID == "" {
		return nil, ValidateControlPlaneAPIKey(apiKey)
	}
	if apiKey != "" {
		return nil, errors.New("configure only one of an API key and AWS workload identity")
	}
	if strings.TrimSuffix(baseURL.String(), "/") != DefaultControlPlaneBaseURL {
		return nil, errors.New("AWS workload identity requires https://api.openai.com")
	}
	exchange, err := transport.ApplyTLSPolicy(http.DefaultTransport, policy, false)
	if err != nil {
		return nil, err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	identity, err := auth.NewWorkloadIdentityAuth(auth.WorkloadIdentity{
		IdentityProviderID: providerID,
		ServiceAccountID:   serviceAccountID,
		Provider: awsSubjectToken{
			policy:   policy,
			observer: transport.NewTLSObserver(policy, "control_plane", logger, nil),
		},
		RefreshBufferSeconds: 60,
	})
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport:     transport.ObserveTLS(exchange, policy, "control_plane", logger, nil),
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context) (string, error) {
		token, err := identity.GetToken(ctx, client)
		if err != nil {
			// SDK errors can include response bodies. Keep credentials out of tunnel logs.
			if oauthErr, ok := errors.AsType[*auth.OAuthError](err); ok {
				return "", fmt.Errorf("OpenAI workload token exchange failed (HTTP %d)", oauthErr.StatusCode)
			}
			return "", errors.New("AWS workload authentication failed")
		}
		return token, nil
	}, nil
}
