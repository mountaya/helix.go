package rest

import (
	"net/http"
	"strings"
	"sync"
)

// allowOrder is the order the Allow header of a 405 lists methods in: the order
// the Router interface declares them.
var allowOrder = []string{
	http.MethodGet,
	http.MethodHead,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
	http.MethodOptions,
}

// routeMethods records the methods registered on each route: what the Allow
// header of a 405 lists, and whether a route's HEAD was implied by its GET.
//
// Routes are keyed by their shape rather than their template. The router holds
// "/things/:id" and "/things/:name" as one route, keeps the template it was given
// first, and answers every request matching either under that one, so a 405 on
// it must list the methods of both.
type routeMethods struct {
	mu sync.RWMutex

	// shapes maps a route's shape to the methods registered on it, each to whether
	// it was implied rather than registered: only a HEAD ever is.
	shapes map[string]map[string]bool

	// wildcards holds the shapes of the routes whose template ends in a wildcard,
	// which a shape alone does not tell from a template ending in a slash.
	wildcards map[string]bool
}

// add records method as registered on the route at template, and reports whether
// a HEAD must be registered along with it: when method is GET, implyHead is set,
// and no HEAD was registered on the route first.
//
// It panics on a HEAD registered after the GET of the same route implied one: the
// router would refuse it as a duplicate, without saying why there is one.
func (m *routeMethods) add(method, template string, implyHead bool) bool {
	shape := routeShape(template)

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.shapes == nil {
		m.shapes = make(map[string]map[string]bool)
		m.wildcards = make(map[string]bool)
	}

	if strings.Contains(template, "*") {
		m.wildcards[shape] = true
	}

	methods, ok := m.shapes[shape]
	if !ok {
		methods = make(map[string]bool)
		m.shapes[shape] = methods
	}

	if implied := methods[http.MethodHead]; method == http.MethodHead && implied {
		panic("rest: HEAD " + template + " is already answered by its GET route; register the HEAD route before the GET one, or set Config.NoImplicitHead")
	}

	methods[method] = false
	if method != http.MethodGet || !implyHead {
		return false
	}

	if _, ok := methods[http.MethodHead]; ok {
		return false
	}

	methods[http.MethodHead] = true
	return true
}

// allow returns the Allow header of a 405 on the route at template: the methods
// registered on it, comma-separated. It is empty for a template no route was
// registered under.
func (m *routeMethods) allow(template string) string {
	shape := routeShape(template)

	m.mu.RLock()
	defer m.mu.RUnlock()

	return allowOf(m.shapes[shape])
}

// allowPath returns the Allow header of a 405 on the route a request to path
// matches, and whether one matches, for a request the router answered 404.
//
// The router answers 404 rather than 405 for a route whose parameter is not the
// last segment of its path ("/things/:id/parts"): its lookup drops the route it
// matched under another method once it has followed the parameter. This finds that
// route again among the ones registered, preferring, segment by segment, a static
// segment to a parameter and a parameter to a wildcard, as the router does. A path
// that matches no route, or one whose methods include method, is not answered here:
// the router's 404 stands.
//
// It stands in for the router until the router answers that 405 itself
// (https://github.com/uptrace/bunrouter/issues/108); from then on it is never
// reached for such a path, and can go.
func (m *routeMethods) allowPath(method, path string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var best []int
	var methods map[string]bool

	for shape, registered := range m.shapes {
		rank, ok := matchShape(shape, m.wildcards[shape], path)
		if !ok || (methods != nil && !rankedBefore(rank, best)) {
			continue
		}

		best, methods = rank, registered
	}

	if methods == nil {
		return "", false
	}

	if _, ok := methods[method]; ok {
		return "", false
	}

	return allowOf(methods), true
}

// matchShape reports whether path is a request to the route of shape, and ranks
// the match segment by segment: 0 for a static segment, 1 for a parameter, 2 for
// the wildcard that takes the rest of the path. A parameter matches one segment
// that is not empty; a wildcard, when the route ends in one, any rest.
func matchShape(shape string, wildcard bool, path string) ([]int, bool) {
	pattern := strings.Split(shape, "/")
	segments := strings.Split(path, "/")

	if wildcard {
		// The wildcard's segment is the shape's last, emptied by routeShape.
		pattern = pattern[:len(pattern)-1]
		if len(segments) < len(pattern) {
			return nil, false
		}
	} else if len(segments) != len(pattern) {
		return nil, false
	}

	rank := make([]int, 0, len(pattern)+1)
	for i, part := range pattern {
		switch part {
		case ":":
			if segments[i] == "" {
				return nil, false
			}

			rank = append(rank, 1)
		case segments[i]:
			rank = append(rank, 0)
		default:
			return nil, false
		}
	}

	if wildcard {
		rank = append(rank, 2)
	}

	return rank, true
}

// rankedBefore reports whether a match ranked a is the router's choice over one
// ranked b: the first segment where they differ decides, the lower rank winning.
func rankedBefore(a, b []int) bool {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}

	return len(a) < len(b)
}

// allowOf returns methods as an Allow header lists them, in allowOrder.
func allowOf(methods map[string]bool) string {
	if len(methods) == 0 {
		return ""
	}

	allowed := make([]string, 0, len(methods))
	for _, method := range allowOrder {
		if _, ok := methods[method]; ok {
			allowed = append(allowed, method)
		}
	}

	return strings.Join(allowed, ", ")
}

// routeShape returns template with the names of its parameters removed, which is
// what the router tells one route from another by: "/things/:" for
// "/things/:id", and "/files/" for "/files/*path", whose wildcard belongs to the
// route of the path it follows.
func routeShape(template string) string {
	if !strings.ContainsAny(template, ":*") {
		return template
	}

	segments := strings.Split(template, "/")
	for i, segment := range segments {
		switch {
		case strings.HasPrefix(segment, ":"):
			segments[i] = ":"
		case strings.HasPrefix(segment, "*"):
			segments[i] = ""
		}
	}

	return strings.Join(segments, "/")
}
