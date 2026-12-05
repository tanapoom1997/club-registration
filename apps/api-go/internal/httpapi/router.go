package httpapi

import (
	"net/http"
	"path"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
)

// handler is a route: its parsed body comes in, an error goes out to respondError.
type handler func(w http.ResponseWriter, r *http.Request, body Body) error

// router matches routes as Fastify does for the Node api. http.ServeMux alone would differ in
// two ways the web app could notice: it answers a known path with the wrong method with 405
// (Fastify: 404, the same as an unknown route) and redirects an unclean path such as
// /api//health (Fastify: 404). Both reach notFound here instead.
type router struct {
	mux *http.ServeMux
}

func newRouter() *router {
	return &router{mux: http.NewServeMux()}
}

// handle adds a route for method and path (a ServeMux pattern path such as /api/rounds/{id}).
// A GET route answers HEAD too, as Fastify's do. The body is parsed before h runs, as Fastify
// parses it before validation and before any guard.
func (rt *router) handle(method, pattern string, h handler) {
	rt.mux.Handle(method+" "+pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readBody(r, true)
		if err == nil {
			err = h(w, r, body)
		}
		if err != nil {
			respondError(w, r, err)
		}
	}))
}

func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect && path.Clean(r.URL.Path) == r.URL.Path {
		if _, pattern := rt.mux.Handler(r); pattern != "" {
			rt.mux.ServeHTTP(w, r)
			return
		}
	}
	notFound(w, r)
}

// notFound answers a request no route takes. Fastify parses its body first, so a broken JSON
// body to an unknown route is still a 400 (or 413) rather than a 404.
func notFound(w http.ResponseWriter, r *http.Request) {
	if _, err := readBody(r, false); err != nil {
		respondError(w, r, err)
		return
	}
	writeErrorBody(w, http.StatusNotFound, apperr.NotFound, "Route not found")
}
