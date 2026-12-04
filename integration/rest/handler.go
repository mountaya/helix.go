package rest

import (
	"net/http"

	"github.com/uptrace/bunrouter"
)

// handlerNotFound is the default handler function if the path is not found (error
// 404). A path the router could not match only because of how it follows a
// parameter is a route after all, and is answered 405 (routeMethods.allowPath).
func (r *rest) handlerNotFound(rw http.ResponseWriter, req bunrouter.Request) error {
	path := req.URL.RawPath
	if path == "" {
		path = req.URL.Path
	}

	if allow, ok := r.methods.allowPath(req.Method, path); ok {
		rw.Header().Set("Allow", allow)

		NewResponseError[NoMetadata](req.Request).
			SetStatus(http.StatusMethodNotAllowed).
			Write(rw)

		return nil
	}

	NewResponseError[NoMetadata](req.Request).
		SetStatus(http.StatusNotFound).
		Write(rw)

	return nil
}

// handlerMethodNotAllowed is the default handler function if the method is not
// allowed (error 405). Its Allow header lists the methods the route takes.
func (r *rest) handlerMethodNotAllowed(rw http.ResponseWriter, req bunrouter.Request) error {
	if allow := r.methods.allow(req.Route()); allow != "" {
		rw.Header().Set("Allow", allow)
	}

	NewResponseError[NoMetadata](req.Request).
		SetStatus(http.StatusMethodNotAllowed).
		Write(rw)

	return nil
}
