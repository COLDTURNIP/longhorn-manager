package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/cockroachdb/errors"
)

// maxInputBodyBytes limits the request body that is read into memory to be
// decoded. The inputs of the API are small; file uploads are streamed by a
// route that does not decode its body.
const maxInputBodyBytes = 1 << 20

// HandleFuncWithInput is a handler that receives the request body decoded
// into the input type of its endpoint. It must not read the body itself: what
// it is given is what the caller was authorized for.
type HandleFuncWithInput[T any] func(rw http.ResponseWriter, req *http.Request, input *T) error

// inputChecks returns the permissions a request needs because of its input,
// with their namespaces and object names filled in. It may read cluster
// state, and returns no check when none applies to the request.
type inputChecks[T any] func(req *http.Request, input *T) (checks, error)

// inputRule is a condition on the request input that no permission can
// express: that the object the input names belongs to the object the URL
// names. It returns why the request is refused, or nothing when it is not. It
// may read cluster state.
type inputRule[T any] func(req *http.Request, input *T) (refusal string, err error)

// inputRoute is the handler of a route whose permissions depend on its
// request input, whatever the input type.
type inputRoute interface {
	// declares returns the kinds of checks the input may add to the ones the
	// route requires.
	declares() checks
	// ruleDescription says which condition the input must meet besides the
	// checks, and is empty when there is none.
	ruleDescription() string
	// guard returns the handler that asks for the checks of the declaration
	// and of the input.
	guard(a *Auth, declaration *routeDeclaration) HandleFuncWithError
}

type inputHandler[T any] struct {
	declared checks
	resolve  inputChecks[T]
	handler  HandleFuncWithInput[T]
	forward  func(HandleFuncWithError) HandleFuncWithError

	ruleText string
	rule     inputRule[T]
}

// withInput declares a handler together with the permissions that depend on
// its request input. declared lists every kind of check resolve may return,
// and says where the namespace and the name of each come from; a check of
// another kind is refused as a bug, which keeps the declaration complete.
//
// The request is parsed once, verified, and run: the body is decoded into T,
// resolve turns it into checks, and h receives that same input. Decoding
// happens in every mode, so that a handler has one code path.
func withInput[T any](declared checks, resolve inputChecks[T], h HandleFuncWithInput[T]) *inputHandler[T] {
	return &inputHandler[T]{declared: declared, resolve: resolve, handler: h}
}

// bodyNamed is the input callback of a route whose body names one object: it
// asks for the check on that object. An empty name asks for the permission on
// every object of the resource.
func bodyNamed[T any](c check, name func(input *T) string) inputChecks[T] {
	return func(_ *http.Request, input *T) (checks, error) {
		return checks{c.Named(name(input))}, nil
	}
}

// forwardedBy puts a forwarder between the checks and the handler. The
// forwarder gets the request with its original body, which the manager it
// forwards to decodes and verifies again.
func (i *inputHandler[T]) forwardedBy(forward func(HandleFuncWithError) HandleFuncWithError) *inputHandler[T] {
	i.forward = forward
	return i
}

// onlyIf adds a condition the input must meet for the handler to run. It is
// evaluated after every check has passed, so that a caller without the
// permission on the object the input names learns nothing about that object.
// description says what must hold, for the log and the permission document.
func (i *inputHandler[T]) onlyIf(description string, rule inputRule[T]) *inputHandler[T] {
	i.ruleText = description
	i.rule = rule
	return i
}

func (i *inputHandler[T]) declares() checks {
	return i.declared
}

func (i *inputHandler[T]) ruleDescription() string {
	return i.ruleText
}

func (i *inputHandler[T]) guard(a *Auth, declaration *routeDeclaration) HandleFuncWithError {
	return func(rw http.ResponseWriter, req *http.Request) error {
		// The permissions the route alone determines come first: a caller
		// without them learns nothing about the body or the cluster state.
		if !a.authorize(rw, req, declaration) {
			return nil
		}

		body, err := io.ReadAll(http.MaxBytesReader(rw, req.Body, maxInputBodyBytes))
		if err != nil {
			return errors.Wrap(err, "failed to read the request body")
		}
		// Decoded the way the handlers did it themselves: the first JSON
		// value of the body.
		input := new(T)
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(input); err != nil {
			return errors.Wrap(err, "failed to decode the request body")
		}

		allowed, err := a.authorizeInput(rw, req, declaration, func() (checks, error) {
			return i.resolve(req, input)
		})
		if err != nil || !allowed {
			return err
		}
		if i.rule != nil {
			allowed, err := a.inputRuleHolds(rw, req, declaration, func() (string, error) {
				return i.rule(req, input)
			})
			if err != nil || !allowed {
				return err
			}
		}

		run := func(rw http.ResponseWriter, req *http.Request) error {
			return i.handler(rw, req, input)
		}
		if i.forward != nil {
			req.Body = io.NopCloser(bytes.NewReader(body))
			run = i.forward(run)
		}
		return run(rw, req)
	}
}
