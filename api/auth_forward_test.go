package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/mux"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authorization/authorizer"
)

const (
	forwardTestPeerNode = "node-2"

	supportBundleOnPeerPath = "/v1/supportbundles/" + forwardTestPeerNode + "/bundle-1"
)

// fakeNodeLocator resolves node IDs to the addresses it is given and counts
// how often it is asked.
type fakeNodeLocator struct {
	addresses map[string]string

	mu      sync.Mutex
	lookups int
}

func (f *fakeNodeLocator) GetCurrentNodeID() string {
	return authTestNode
}

func (f *fakeNodeLocator) Node2APIAddress(nodeID string) (string, error) {
	f.mu.Lock()
	f.lookups++
	f.mu.Unlock()

	address, ok := f.addresses[nodeID]
	if !ok {
		return "", fmt.Errorf("cannot find longhorn manager on node %v", nodeID)
	}
	return address, nil
}

func (f *fakeNodeLocator) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

// permissionAuthorizer allows the "<verb> <resource>" pairs it is given and
// records every question it is asked as "<verb> <resource> <name>".
type permissionAuthorizer struct {
	allowed []string

	mu    sync.Mutex
	asked []string
}

func (f *permissionAuthorizer) Authorize(_ context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	f.mu.Lock()
	f.asked = append(f.asked, attrs.GetVerb()+" "+attrs.GetResource()+" "+attrs.GetName())
	f.mu.Unlock()

	if slices.Contains(f.allowed, attrs.GetVerb()+" "+attrs.GetResource()) {
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionNoOpinion, "no RBAC rule matched", nil
}

func (f *permissionAuthorizer) questions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

// recordingUpstream stands in for whatever a request is forwarded to and
// keeps the requests it receives.
type recordingUpstream struct {
	*httptest.Server

	mu       sync.Mutex
	requests []recordedRequest
}

type recordedRequest struct {
	method string
	path   string
	header http.Header
	body   string
}

func newRecordingUpstream(t *testing.T) *recordingUpstream {
	t.Helper()

	upstream := &recordingUpstream{}
	upstream.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		upstream.mu.Lock()
		upstream.requests = append(upstream.requests, recordedRequest{
			method: req.Method,
			path:   req.URL.Path,
			header: req.Header.Clone(),
			body:   string(body),
		})
		upstream.mu.Unlock()
		rw.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

func (u *recordingUpstream) address() string {
	return u.Listener.Addr().String()
}

func (u *recordingUpstream) received() []recordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.requests)
}

// newForwardTestEnv builds the real router of one manager. Its forwarder
// finds the managers of other nodes at the given addresses, and its caller
// holds the given "<verb> <resource>" permissions.
func newForwardTestEnv(t *testing.T, mode AuthMode, nodeAddresses map[string]string, permissions ...string) (*authTestEnv, *fakeNodeLocator, *permissionAuthorizer) {
	t.Helper()

	locator := &fakeNodeLocator{addresses: nodeAddresses}
	authz := &permissionAuthorizer{allowed: permissions}
	env := &authTestEnv{authn: &fakeAuthenticator{}, locator: locator}
	env.build(t, func(logger logrus.FieldLogger) *Auth {
		return NewAuth(mode, authTestNamespace, env.authn, authz, logger)
	})
	return env, locator, authz
}

func TestForwardToManagerCarriesCallerToken(t *testing.T) {
	for _, mode := range []AuthMode{AuthModeDisabled, AuthModeAudit, AuthModeEnforced} {
		t.Run(string(mode), func(t *testing.T) {
			peer := newRecordingUpstream(t)
			env, _, _ := newForwardTestEnv(t, mode, map[string]string{forwardTestPeerNode: peer.address()}, "get supportbundles")

			rec := env.do("GET", supportBundleOnPeerPath, tokenDedicatedAudience, "")

			assert.Equal(t, http.StatusNoContent, rec.Code, "the answer of the peer manager is passed on")
			received := peer.received()
			require.Len(t, received, 1)
			assert.Equal(t, supportBundleOnPeerPath, received[0].path)
			assert.Equal(t, "Bearer "+tokenDedicatedAudience, received[0].header.Get("Authorization"))
		})
	}
}

// In audit mode a request the authenticator rejects is still served, so it is
// forwarded with whatever credential it came with.
func TestForwardToManagerInAuditModeKeepsRejectedCredential(t *testing.T) {
	peer := newRecordingUpstream(t)
	env, _, _ := newForwardTestEnv(t, AuthModeAudit, map[string]string{forwardTestPeerNode: peer.address()})

	rec := env.do("GET", supportBundleOnPeerPath, tokenForeignAudience, "")

	assert.Equal(t, http.StatusNoContent, rec.Code)
	received := peer.received()
	require.Len(t, received, 1)
	assert.Equal(t, "Bearer "+tokenForeignAudience, received[0].header.Get("Authorization"))
}

func TestForwardedRequestIsAuthenticatedAndAuthorizedAgainByTargetManager(t *testing.T) {
	testCases := []struct {
		name              string
		targetPermissions []string
		expectForbidden   bool
	}{
		{name: "target manager allows", targetPermissions: []string{"get supportbundles"}},
		{name: "target manager denies", expectForbidden: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// The target manager owns the node, so it serves the request itself.
			targetServer := httptest.NewUnstartedServer(nil)
			t.Cleanup(targetServer.Close)
			addresses := map[string]string{forwardTestPeerNode: targetServer.Listener.Addr().String()}

			target, _, targetAuthz := newForwardTestEnv(t, AuthModeEnforced, addresses, tc.targetPermissions...)
			targetServer.Config.Handler = target.router
			targetServer.Start()

			first, _, firstAuthz := newForwardTestEnv(t, AuthModeEnforced, addresses, "get supportbundles")

			rec := first.do("GET", supportBundleOnPeerPath, tokenDedicatedAudience, "")

			assert.Equal(t, []string{"get supportbundles bundle-1"}, firstAuthz.questions())
			assert.Equal(t, 1, target.authn.callCount(), "the target manager reviews the token itself")
			assert.Equal(t, []string{"get supportbundles bundle-1"}, targetAuthz.questions(), "the target manager checks the permission itself")
			if tc.expectForbidden {
				assert.Equal(t, http.StatusForbidden, rec.Code)
				assert.Contains(t, rec.Body.String(), `user \"alice\" is not allowed to get supportbundles.longhorn.io \"bundle-1\"`)
			} else {
				assert.NotContains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rec.Code)
			}
		})
	}
}

func TestForwardedRequestWithoutTokenIsRejectedByTargetManager(t *testing.T) {
	targetServer := httptest.NewUnstartedServer(nil)
	t.Cleanup(targetServer.Close)
	addresses := map[string]string{forwardTestPeerNode: targetServer.Listener.Addr().String()}

	target, _, _ := newForwardTestEnv(t, AuthModeEnforced, addresses, "get supportbundles")
	targetServer.Config.Handler = target.router
	targetServer.Start()

	// A manager that does not check callers yet, as during a rolling change of
	// the mode, forwards what it was given.
	first, _, _ := newForwardTestEnv(t, AuthModeDisabled, addresses)

	assert.Equal(t, http.StatusUnauthorized, first.do("GET", supportBundleOnPeerPath, "", "").Code)
}

func TestAuthorizationCompletesBeforeForwardTargetIsResolved(t *testing.T) {
	testCases := []struct {
		name        string
		method      string
		path        string
		expectCheck string
	}{
		{
			name:   "forward to the manager of another node",
			method: "GET", path: supportBundleOnPeerPath,
			expectCheck: "get supportbundles bundle-1",
		},
		{
			// Without the check, looking up the backing image fails first.
			name:   "backing image download",
			method: "GET", path: "/v1/backingimages/missing/download",
			expectCheck: "get backingimages missing",
		},
		{
			name:   "backing image upload",
			method: "POST", path: "/v1/backingimages/missing?action=upload",
			expectCheck: "update backingimages missing",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			peer := newRecordingUpstream(t)
			env, locator, authz := newForwardTestEnv(t, AuthModeEnforced, map[string]string{forwardTestPeerNode: peer.address()})

			rec := env.do(tc.method, tc.path, tokenDedicatedAudience, "")

			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Equal(t, []string{tc.expectCheck}, authz.questions())
			assert.Zero(t, locator.lookupCount(), "the forward target must not be looked up")
			assert.Empty(t, peer.received(), "nothing must be forwarded")
		})
	}
}

// The data-plane targets of the real routes come from running pods and a gRPC
// call, so these tests mount the forwarder with a fixed target behind the real
// authentication middleware and permission wrapper.
func TestForwardToDataPlaneNeverCarriesCallerToken(t *testing.T) {
	testCases := []struct {
		name       string
		method     string
		path       string
		permission string
		mount      func(s *Server, dataPlaneAddress string) HandleFuncWithError
		expectPath string
	}{
		{
			name:   "backing image download",
			method: "GET", path: "/v1/backingimages/image-1/download",
			permission: "get backingimages",
			mount: func(s *Server, dataPlaneAddress string) HandleFuncWithError {
				parameters := func(*http.Request) (map[string]string, error) {
					return map[string]string{ParameterKeyAddress: dataPlaneAddress, ParameterKeyFilePath: "image-1-file"}, nil
				}
				return s.auth.guard(&routeDeclaration{required: checks{get("backingimages").NameFromURL("name")}},
					s.fwd.Handler(s.fwd.HandleProxyRequestForBackingImageDownload, parameters, s.BackingImageProxyFallback))
			},
			expectPath: "/v1/files/image-1-file/download",
		},
		{
			name:   "backing image upload",
			method: "POST", path: "/v1/backingimages/image-1?action=upload",
			permission: "update backingimages",
			mount: func(s *Server, dataPlaneAddress string) HandleFuncWithError {
				parameters := func(*http.Request) (map[string]string, error) {
					return map[string]string{ParameterKeyAddress: dataPlaneAddress}, nil
				}
				return s.auth.guard(&routeDeclaration{required: checks{update("backingimages").NameFromURL("name")}},
					s.fwd.Handler(s.fwd.HandleProxyRequestForBackingImageUpload, parameters, s.BackingImageGet))
			},
			expectPath: "/v1/file",
		},
	}
	for _, tc := range testCases {
		for _, mode := range []AuthMode{AuthModeDisabled, AuthModeAudit, AuthModeEnforced} {
			t.Run(tc.name+" "+string(mode), func(t *testing.T) {
				dataPlane := newRecordingUpstream(t)
				env, _, _ := newForwardTestEnv(t, mode, nil, tc.permission)

				router := mux.NewRouter()
				router.Use(env.server.auth.Middleware)
				router.Methods(tc.method).Path("/v1/backingimages/{name}{suffix:.*}").
					Handler(HandleError(NewSchema(), tc.mount(env.server, dataPlane.address())))

				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("file content"))
				req.Header.Set("Authorization", "Bearer "+tokenDedicatedAudience)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				assert.Equal(t, http.StatusNoContent, rec.Code, "the answer of the data-plane pod is passed on")
				received := dataPlane.received()
				require.Len(t, received, 1)
				assert.Equal(t, tc.expectPath, received[0].path)
				assert.Equal(t, "file content", received[0].body)
				assert.NotContains(t, received[0].header, "Authorization")
			})
		}
	}
}

// A credential the authenticator did not accept, or did not look at, must not
// reach a data-plane pod either.
func TestForwardToDataPlaneDropsUnverifiedCredential(t *testing.T) {
	dataPlane := newRecordingUpstream(t)
	env, _, _ := newForwardTestEnv(t, AuthModeAudit, nil)

	parameters := func(*http.Request) (map[string]string, error) {
		return map[string]string{ParameterKeyAddress: dataPlane.address()}, nil
	}
	router := mux.NewRouter()
	router.Use(env.server.auth.Middleware)
	router.Methods("POST").Path("/v1/backingimages/{name}").Handler(HandleError(NewSchema(),
		env.server.fwd.Handler(env.server.fwd.HandleProxyRequestForBackingImageUpload, parameters, env.server.BackingImageGet)))

	req := httptest.NewRequest("POST", "/v1/backingimages/image-1?action=upload", strings.NewReader("file content"))
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNoContent, rec.Code)
	received := dataPlane.received()
	require.Len(t, received, 1)
	assert.NotContains(t, received[0].header, "Authorization")
}

// The authenticator also accepts a token in a websocket subprotocol. A
// data-plane pod must not see that one either.
func TestForwardToDataPlaneDropsWebsocketProtocolToken(t *testing.T) {
	testCases := []struct {
		name            string
		protocols       []string
		expectProtocols []string
	}{
		{
			name:            "token next to another protocol",
			protocols:       []string{"base64url.bearer.authorization.k8s.io.c2VjcmV0, v4.channel.k8s.io"},
			expectProtocols: []string{"v4.channel.k8s.io"},
		},
		{
			name:            "token in a header of its own",
			protocols:       []string{"v4.channel.k8s.io", "base64url.bearer.authorization.k8s.io.c2VjcmV0"},
			expectProtocols: []string{"v4.channel.k8s.io"},
		},
		{
			name:      "token only",
			protocols: []string{"base64url.bearer.authorization.k8s.io.c2VjcmV0"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dataPlane := newRecordingUpstream(t)
			env, _, _ := newForwardTestEnv(t, AuthModeDisabled, nil)

			parameters := func(*http.Request) (map[string]string, error) {
				return map[string]string{ParameterKeyAddress: dataPlane.address()}, nil
			}
			router := mux.NewRouter()
			router.Use(env.server.auth.Middleware)
			router.Methods("POST").Path("/v1/backingimages/{name}").Handler(HandleError(NewSchema(),
				env.server.fwd.Handler(env.server.fwd.HandleProxyRequestForBackingImageUpload, parameters, env.server.BackingImageGet)))

			req := httptest.NewRequest("POST", "/v1/backingimages/image-1?action=upload", strings.NewReader("file content"))
			for _, protocols := range tc.protocols {
				req.Header.Add("Sec-WebSocket-Protocol", protocols)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusNoContent, rec.Code)
			received := dataPlane.received()
			require.Len(t, received, 1)
			assert.Equal(t, tc.expectProtocols, received[0].header.Values("Sec-WebSocket-Protocol"))
		})
	}
}
