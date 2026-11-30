package api

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"
)

// These tests forward through the authenticator of the Kubernetes API server
// library itself, which is what removes the token from the request.
func TestKubeAuthForwardToManagerCarriesCallerToken(t *testing.T) {
	websocketProtocols := "base64url.bearer.authorization.k8s.io." + base64.RawURLEncoding.EncodeToString([]byte(kubeTokenDefault)) + ", v4.channel.k8s.io"

	testCases := []struct {
		name          string
		header        http.Header
		expectForward http.Header
	}{
		{
			name:          "token in the Authorization header",
			header:        http.Header{"Authorization": {"Bearer " + kubeTokenDedicated}},
			expectForward: http.Header{"Authorization": {"Bearer " + kubeTokenDedicated}},
		},
		{
			// The websocket subprotocols are no credential: they are forwarded
			// as they came, next to the token.
			name: "token in the Authorization header of a websocket upgrade",
			header: http.Header{
				"Authorization":          {"Bearer " + kubeTokenDedicated},
				"Connection":             {"Upgrade"},
				"Upgrade":                {"websocket"},
				"Sec-Websocket-Protocol": {websocketProtocols},
			},
			expectForward: http.Header{
				"Authorization":          {"Bearer " + kubeTokenDedicated},
				"Sec-Websocket-Protocol": {websocketProtocols},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			kube := httptest.NewServer(&fakeKubeAPIServer{allowedVerbs: []string{"get"}})
			t.Cleanup(kube.Close)
			peer := newRecordingUpstream(t)

			env := &authTestEnv{locator: &fakeNodeLocator{addresses: map[string]string{forwardTestPeerNode: peer.address()}}}
			env.build(t, func(logger logrus.FieldLogger) *Auth {
				config := &rest.Config{Host: kube.URL}
				config.ContentType = "application/json"
				auth, err := NewKubeAuth(AuthModeEnforced, authTestNamespace, config, logger)
				require.NoError(t, err)
				return auth
			})

			req := httptest.NewRequest("GET", supportBundleOnPeerPath, nil)
			req.Header = tc.header.Clone()
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusNoContent, rec.Code, "the answer of the peer manager is passed on")
			received := peer.received()
			require.Len(t, received, 1)
			for _, name := range []string{"Authorization", "Sec-Websocket-Protocol"} {
				assert.Equal(t, tc.expectForward[name], received[0].header[name], name)
			}
		})
	}
}
