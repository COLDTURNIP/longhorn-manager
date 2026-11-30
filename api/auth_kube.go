package api

import (
	"time"

	"github.com/cockroachdb/errors"
	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/apis/apiserver"
	"k8s.io/apiserver/pkg/authentication/authenticatorfactory"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	// Every uncached request costs a TokenReview and a SubjectAccessReview.
	// The client-go defaults (5 QPS, burst 10) throttle after a handful of
	// them, so use the limits the Kubernetes API server library uses for its
	// own delegated authentication.
	authKubeAPIQPS   = 200
	authKubeAPIBurst = 400

	authReviewCacheTTL = 10 * time.Second
)

// NewKubeAuth returns an Auth that delegates authentication (TokenReview) and
// authorization (SubjectAccessReview) to the Kubernetes API server, which
// requires the system:auth-delegator ClusterRole. Verdicts are cached, so a
// revoked token or permission stays valid for the cache lifetime.
func NewKubeAuth(mode AuthMode, namespace string, config *rest.Config, logger logrus.FieldLogger) (*Auth, error) {
	if mode == AuthModeDisabled {
		return NewAuth(mode, namespace, nil, nil, logger), nil
	}

	config = rest.CopyConfig(config)
	config.QPS = authKubeAPIQPS
	config.Burst = authKubeAPIBurst
	config.Timeout = authReviewTimeout

	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create the client for API auth reviews")
	}

	backoff := wait.Backoff{
		Duration: 500 * time.Millisecond,
		Factor:   1.5,
		Jitter:   0.2,
		Steps:    5,
	}

	// No implicit audiences: an answer that ignores the requested audience
	// must not be taken as valid for it.
	authn, _, err := authenticatorfactory.DelegatingAuthenticatorConfig{
		Anonymous:                &apiserver.AnonymousAuthConfig{Enabled: false},
		TokenAccessReviewClient:  kubeClient.AuthenticationV1(),
		TokenAccessReviewTimeout: authReviewTimeout,
		WebhookRetryBackoff:      &backoff,
		CacheTTL:                 authReviewCacheTTL,
	}.New()
	if err != nil {
		return nil, errors.Wrap(err, "failed to create the delegating authenticator")
	}

	authz, err := authorizerfactory.DelegatingAuthorizerConfig{
		SubjectAccessReviewClient: kubeClient.AuthorizationV1(),
		AllowCacheTTL:             authReviewCacheTTL,
		DenyCacheTTL:              authReviewCacheTTL,
		WebhookRetryBackoff:       &backoff,
	}.New()
	if err != nil {
		return nil, errors.Wrap(err, "failed to create the delegating authorizer")
	}

	return NewAuth(mode, namespace, authn, authz, logger), nil
}
