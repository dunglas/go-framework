package web

import (
	"bytes"
	"net/http"
	"slices"
)

// WrapHandler adapts a standard [http.Handler] into a [Handler]. The wrapped
// handler writes directly to the response writer after middleware returns, so
// middleware can add headers and cookies to the response but cannot inspect
// its status code or body.
//
// To mount a standard handler without automatic request body parsing, register
// it with [go.laravel.com/routing.Router.Handle] rather than a verb method
// such as Post.
func WrapHandler(handler http.Handler) Handler {
	return func(r *Request) *Response {
		res := newResponse("", nil)
		res.stream = func(w http.ResponseWriter, _ *Request) { handler.ServeHTTP(w, r.Request) }

		return res
	}
}

// WrapStreamHandler adapts a standard [http.Handler] that streams for as long
// as its client stays, such as a server-sent events endpoint. Unlike
// [WrapHandler], it cancels the request when the server begins shutting
// down, so the handler ends instead of holding the shutdown up.
func WrapStreamHandler(handler http.Handler) Handler {
	return func(r *Request) *Response {
		res := newResponse("", nil)
		res.stream = func(w http.ResponseWriter, _ *Request) {
			defer r.cancelOnStop()()
			handler.ServeHTTP(w, r.Request)
		}

		return res
	}
}

// WrapMiddleware adapts a standard net/http middleware function into a
// [Middleware]:
//
//	route.Middleware(web.WrapMiddleware(nosurf.NewPure))
//
// For buffered responses, the wrapped middleware observes the inner status,
// headers, and body, and its output becomes the returned [*Response]. For
// streamed responses and files, the middleware can modify headers only.
//
// The wrapped function pointer serves as the middleware's identity in a
// [Stack], so passing WrapMiddleware with the same function removes, replaces,
// or excludes it.
func WrapMiddleware(middleware func(http.Handler) http.Handler) Middleware {
	return wrapped{middleware}
}

// wrapped is a standard middleware made a [Middleware].
type wrapped struct {
	standard func(http.Handler) http.Handler
}

func (m wrapped) Handle(r *Request, next Next) *Response {
	var inner *Response
	handler := m.standard(http.HandlerFunc(func(w http.ResponseWriter, hr *http.Request) {
		inner = next(r.WithHTTP(hr))
		for key, values := range inner.Header {
			// The response varies by what each layer read, so the
			// middleware's Vary is kept with the handler's.
			if key == "Vary" {
				values = slices.Concat(w.Header()[key], values)
			}
			w.Header()[key] = values
		}
		if inner.stream == nil {
			w.WriteHeader(inner.status())
			w.Write(inner.Body)
		}
	}))

	recorded := &recorder{header: http.Header{}}
	handler.ServeHTTP(recorded, r.Request)

	res := &Response{Status: recorded.status, Header: recorded.header, Body: recorded.body.Bytes()}
	if inner != nil {
		res.cookies = inner.cookies
		if inner.stream != nil {
			// A stream writes directly to the connection after standard
			// middleware returns, so drop any Content-Encoding the
			// middleware added for a body it never encoded.
			if inner.Header.Get("Content-Encoding") == "" {
				res.Header.Del("Content-Encoding")
			}
			res.Status, res.Body, res.stream, res.request = inner.Status, nil, inner.stream, inner.request
		}
	}

	return res
}

// A recorder is the response writer a standard middleware writes to.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *recorder) Header() http.Header {
	return w.header
}

func (w *recorder) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
}

func (w *recorder) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)

	return w.body.Write(p)
}
