package eskip

//go:generate goyacc -l -v "" -o parser.go -p eskip parser.y

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/url"
	"regexp"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

const (
	ApplicationAnnotationKey         = "Application"
	duplicateHeaderPredicateErrorFmt = "duplicate header predicate: %s"
	zoneQueryParam                   = "zone"
)

var (
	errDuplicatePathTreePredicate = errors.New("duplicate path tree predicate")
	errDuplicateMethodPredicate   = errors.New("duplicate method predicate")
)

// NewEditor creates an Editor PreProcessor, that matches routes and
// replaces the content. For example to replace Source predicates with
// ClientIP predicates you can use
// --edit-route='/Source[(](.*)[)]/ClientIP($1)/', which will change
// routes as you can see:
//
//	# input
//	r0: Source("127.0.0.1/8", "10.0.0.0/8") -> inlineContent("OK") -> <shunt>;
//	# actual route
//	edit_r0: ClientIP("127.0.0.1/8", "10.0.0.0/8") -> inlineContent("OK") -> <shunt>;
func NewEditor(reg *regexp.Regexp, repl string) *Editor {
	return &Editor{
		reg:  reg,
		repl: repl,
	}
}

type Editor struct {
	reg  *regexp.Regexp
	repl string
}

// NewClone creates a Clone PreProcessor, that matches routes and
// replaces the content of the cloned routes. For example to migrate from Source to
// ClientIP predicates you can use
// --clone-route='/Source[(](.*)[)]/ClientIP($1)/', which will change
// routes as you can see:
//
//	# input
//	r0: Source("127.0.0.1/8", "10.0.0.0/8") -> inlineContent("OK") -> <shunt>;
//	# actual route
//	clone_r0: ClientIP("127.0.0.1/8", "10.0.0.0/8") -> inlineContent("OK") -> <shunt>;
//	r0: Source("127.0.0.1/8", "10.0.0.0/8") -> inlineContent("OK") -> <shunt>;
func NewClone(reg *regexp.Regexp, repl string) *Clone {
	return &Clone{
		reg:  reg,
		repl: repl,
	}
}

type Clone struct {
	reg  *regexp.Regexp
	repl string
}

func (e *Editor) Do(routes []*Route) []*Route {
	if e.reg == nil {
		return routes
	}

	canonicalRoutes := CanonicalList(routes)

	for i, r := range canonicalRoutes {
		rr := new(Route)
		*rr = *r
		if doOneRoute(e.reg, e.repl, rr) {
			routes[i] = rr
		}
	}

	return routes
}

func (c *Clone) Do(routes []*Route) []*Route {
	if c.reg == nil {
		return routes
	}

	canonicalRoutes := CanonicalList(routes)

	result := make([]*Route, len(routes), 2*len(routes))
	copy(result, routes)
	for _, r := range canonicalRoutes {
		rr := new(Route)
		*rr = *r

		rr.Id = "clone_" + rr.Id
		predicates := make([]*Predicate, len(r.Predicates))
		for k, p := range r.Predicates {
			q := *p
			predicates[k] = &q
		}
		rr.Predicates = predicates

		filters := make([]*Filter, len(r.Filters))
		for k, f := range r.Filters {
			ff := *f
			filters[k] = &ff
		}
		rr.Filters = filters

		if doOneRoute(c.reg, c.repl, rr) {
			result = append(result, rr)
		}
	}

	return result
}

func doOneRoute(rx *regexp.Regexp, repl string, r *Route) bool {
	if rx == nil {
		return false
	}
	var changed bool

	for i, p := range r.Predicates {
		ps := p.String()
		pss := rx.ReplaceAllString(ps, repl)
		sps := string(pss)
		if ps == sps {
			continue
		}

		pp, err := ParsePredicates(sps)
		if err != nil {
			log.Errorf("Failed to parse predicate: %v", err)
			continue
		}

		r.Predicates[i] = pp[0]
		changed = true
	}

	for i, f := range r.Filters {
		fs := f.String()
		fss := rx.ReplaceAllString(fs, repl)
		sfs := string(fss)
		if fs == sfs {
			continue
		}

		ff, err := ParseFilters(sfs)
		if err != nil {
			log.Errorf("Failed to parse filter: %v", err)
			continue
		}

		r.Filters[i] = ff[0]
		changed = true
	}

	return changed
}

// DefaultFilters implements the routing.PreProcessor interface and
// should be used with the routing package.
type DefaultFilters struct {
	Prepend []*Filter
	Append  []*Filter
}

// Do implements the interface routing.PreProcessor. It appends and
// prepends filters stored to incoming routes and returns the modified
// version of routes.
func (df *DefaultFilters) Do(routes []*Route) []*Route {
	pn := len(df.Prepend)
	an := len(df.Append)
	if pn == 0 && an == 0 {
		return routes
	}

	nextRoutes := make([]*Route, len(routes))
	for i, r := range routes {
		nextRoutes[i] = new(Route)
		*nextRoutes[i] = *r

		fn := len(r.Filters)

		filters := make([]*Filter, fn+pn+an)
		copy(filters[:pn], df.Prepend)
		copy(filters[pn:pn+fn], r.Filters)
		copy(filters[pn+fn:], df.Append)

		nextRoutes[i].Filters = filters
	}

	return nextRoutes
}

// BackendType indicates whether a route is a network backend, a shunt, or a loopback.
type BackendType int

const (
	NetworkBackend = iota
	ShuntBackend
	LoopBackend
	DynamicBackend
	LBBackend
	ForwardBackend
)

type fwdBackend struct {
	target string
}

func ForwardPreProcessor(s string) *fwdBackend {
	return &fwdBackend{
		target: s,
	}
}

func forwardLoopFlag(routeID, target string) string {
	sum := sha256.Sum256([]byte(target))
	return fmt.Sprintf("%s:%x", routeID, sum[:8])
}

func preserveAnnotateFilters(filters []*Filter) []*Filter {
	var preserved []*Filter
	for _, f := range filters {
		if f.Name == "annotate" {
			preserved = append(preserved, f)
		}
	}
	return preserved
}

func (fb *fwdBackend) Do(routes []*Route) []*Route {
	if fb.target == "" {
		return routes
	}

	var nextRoutes []*Route
	var loopRoutes []*Route
	for i, r := range routes {
		if r.BackendType != ForwardBackend {
			continue
		}

		if nextRoutes == nil {
			nextRoutes = make([]*Route, len(routes))
			copy(nextRoutes, routes)
		}

		flag := forwardLoopFlag(r.Id, fb.target)

		fwdRoute := r.Copy()
		fwdRoute.Backend = fb.target
		fwdRoute.BackendType = NetworkBackend
		fwdRoute.Filters = append(preserveAnnotateFilters(fwdRoute.Filters), &Filter{
			Name: "appendRequestHeader",
			Args: []interface{}{"x-skipper-request-flags", flag},
		})
		nextRoutes[i] = fwdRoute

		loopRoute := r.Copy()
		loopRoute.Id += "_loop"
		loopRoute.BackendType = ShuntBackend
		loopRoute.Backend = ""
		for j, p := range loopRoute.Predicates {
			switch p.Name {
			case "Traffic", "TrafficSegment":
				loopRoute.Predicates[j] = &Predicate{Name: "True"}
			}
		}
		loopRoute.Predicates = append(loopRoute.Predicates, &Predicate{
			Name: "HeaderRegexp",
			Args: []interface{}{"x-skipper-request-flags", fmt.Sprintf(`(^|,\s*)%s(\s*,|$)`, regexp.QuoteMeta(flag))},
		})
		loopRoute.Filters = append(preserveAnnotateFilters(loopRoute.Filters),
			&Filter{
				Name: "setResponseHeader",
				Args: []interface{}{"x-skipper-response-flags", fmt.Sprintf("routing-loop-detected in route %q", r.Id)},
			},
			&Filter{
				Name: "status",
				Args: []interface{}{465},
			},
			&Filter{
				Name: "inlineContent",
				Args: []interface{}{fmt.Sprintf("routing-loop-detected in route %q", r.Id)},
			},
		)
		loopRoutes = append(loopRoutes, loopRoute)
	}

	if nextRoutes == nil {
		return routes
	}

	return append(nextRoutes, loopRoutes...)
}

var errMixedProtocols = errors.New("loadbalancer endpoints cannot have mixed protocols")

// Route definition used during the parser processes the raw routing
// document.
type parsedRoute struct {
	id          string
	predicates  []*Predicate
	filters     []*Filter
	shunt       bool
	loopback    bool
	dynamic     bool
	lbBackend   bool
	forward     bool
	backend     string
	lbAlgorithm string
	lbEndpoints []string
}

// A Predicate object represents a parsed, in-memory, route matching predicate
// that is defined by extensions.
type Predicate struct {
	// The name of the custom predicate as referenced
	// in the route definition. E.g. 'Foo'.
	Name string `json:"name"`

	// The arguments of the predicate as defined in the
	// route definition. The arguments can be of type
	// float64 or string (string for both strings and
	// regular expressions).
	Args []interface{} `json:"args"`
}

func (p *Predicate) String() string {
	return fmt.Sprintf("%s(%s)", p.Name, argsString(p.Args))
}

// A Filter object represents a parsed, in-memory filter expression.
type Filter struct {
	// name of the filter specification
	Name string `json:"name"`

	// filter args applied within a particular route
	Args []interface{} `json:"args"`
}

func (f *Filter) String() string {
	return fmt.Sprintf("%s(%s)", f.Name, argsString(f.Args))
}

// A Route object represents a parsed, in-memory route definition.
type Route struct {
	// ID of the route definition.
	// E.g. route1: ...
	Id string

	// Deprecated, use Predicate instances with the name "Path".
	//
	// Exact path to be matched.
	// E.g. Path("/some/path")
	Path string

	// Host regular expressions to match.
	// E.g. Host(/[.]example[.]org/)
	HostRegexps []string

	// Path regular expressions to match.
	// E.g. PathRegexp(/\/api\//)
	PathRegexps []string

	// Method to match.
	// E.g. Method("HEAD")
	Method string

	// Exact header definitions to match.
	// E.g. Header("Accept", "application/json")
	Headers map[string]string

	// Header regular expressions to match.
	// E.g. HeaderRegexp("Accept", /\Wapplication\/json\W/)
	HeaderRegexps map[string][]string

	// Custom predicates to match.
	// E.g. Traffic(.3)
	Predicates []*Predicate

	// Set of filters in a particular route.
	// E.g. redirect(302, "https://www.example.org/hello")
	Filters []*Filter

	// Indicates that the parsed route has a shunt backend.
	// (<shunt>, no forwarding to a backend)
	//
	// Deprecated, use the BackendType field instead.
	Shunt bool

	// Indicates that the parsed route is a shunt, loopback or
	// it is forwarding to a network backend.
	BackendType BackendType

	// The address of a backend for a parsed route.
	// E.g. "https://www.example.org"
	Backend string

	// LBAlgorithm stores the name of the load balancing algorithm
	// in case of load balancing backends.
	LBAlgorithm string

	// LBEndpoints stores one or more backend endpoint in case of
	// load balancing backends.
	LBEndpoints []*LBEndpoint

	// Name is deprecated and not used.
	Name string

	// Namespace is deprecated and not used.
	Namespace string
}

func NewLBEndpoints(eps []string) []*LBEndpoint {
	if len(eps) == 0 {
		return nil
	}
	result := make([]*LBEndpoint, len(eps))
	slab := make([]LBEndpoint, len(eps))

	for i := range eps {
		initLBEndpoint(&slab[i], eps[i])
		result[i] = &slab[i]
	}

	return result
}

func LBEndpointString(eps []*LBEndpoint) []string {
	if len(eps) == 0 {
		return nil
	}
	result := make([]string, len(eps))

	for i := range eps {
		result[i] = eps[i].String()
	}

	return result
}

type LBEndpoint struct {
	Address string
	Zone    string
}

func (ep LBEndpoint) String() string {
	return ep.Address
}

// StringWithZone returns the endpoint address with the availability zone encoded
// as a "zone" query parameter.
func (ep LBEndpoint) StringWithZone() string {
	if ep.Zone == "" {
		return ep.Address
	}
	return ep.Address + "?" + zoneQueryParam + "=" + url.QueryEscape(ep.Zone)
}

// newLBEndpoint builds an LBEndpoint from a endpoint string, extracting the
// availability zone from the "zone" query parameter if present. Only the "zone"
// key is stripped; the remaining address is kept clean. Address must not carry
// the zone param so that it can be used as it was originally defined
func newLBEndpoint(s string) *LBEndpoint {
	var ep LBEndpoint
	initLBEndpoint(&ep, s)
	return &ep
}

func initLBEndpoint(ep *LBEndpoint, s string) {
	qIdx := strings.IndexByte(s, '?')
	if qIdx < 0 {
		ep.Address = s
		return
	}

	rawQuery := s[qIdx+1:]
	if strings.HasPrefix(rawQuery, zoneQueryParam+"=") &&
		!strings.ContainsAny(rawQuery, "&%+#") {
		zone := rawQuery[len(zoneQueryParam)+1:]
		if zone == "" {
			ep.Address = s
			return
		}
		ep.Address = s[:qIdx]
		ep.Zone = zone
		return
	}

	u, err := url.Parse(s)
	if err != nil {
		ep.Address = s
		return
	}

	q := u.Query()
	zone := q.Get(zoneQueryParam)
	if zone == "" {
		ep.Address = s
		return
	}

	q.Del(zoneQueryParam)
	u.RawQuery = q.Encode()
	ep.Address = u.String()
	ep.Zone = zone
}

type RoutePredicate func(*Route) bool

// RouteInfo contains a route id, plus the loaded and parsed route or
// the parse error in case of failure.
type RouteInfo struct {
	// The route id plus the route data or if parsing was successful.
	Route

	// The parsing error if the parsing failed.
	ParseError error
}

// Copy copies a filter to a new filter instance. The argument values are copied in a shallow way.
func (f *Filter) Copy() *Filter {
	c := *f
	c.Args = make([]interface{}, len(f.Args))
	copy(c.Args, f.Args)
	return &c
}

// Copy copies a predicate to a new filter instance. The argument values are copied in a shallow way.
func (p *Predicate) Copy() *Predicate {
	c := *p
	c.Args = make([]interface{}, len(p.Args))
	copy(c.Args, p.Args)
	return &c
}

// Copy copies a route to a new route instance with all the slice and map fields copied deep.
func (r *Route) Copy() *Route {
	c := *r

	totalStrings := len(r.HostRegexps) + len(r.PathRegexps)
	for _, vs := range r.HeaderRegexps {
		totalStrings += len(vs)
	}
	var strSlab []string
	if totalStrings > 0 {
		strSlab = make([]string, totalStrings)
	}

	if n := len(r.HostRegexps); n > 0 {
		c.HostRegexps = strSlab[:n:n]
		copy(c.HostRegexps, r.HostRegexps)
		strSlab = strSlab[n:]
	}

	if n := len(r.PathRegexps); n > 0 {
		c.PathRegexps = strSlab[:n:n]
		copy(c.PathRegexps, r.PathRegexps)
		strSlab = strSlab[n:]
	}

	if len(r.Headers) > 0 {
		c.Headers = maps.Clone(r.Headers)
	}

	if len(r.HeaderRegexps) > 0 {
		c.HeaderRegexps = make(map[string][]string, len(r.HeaderRegexps))
		for k, vs := range r.HeaderRegexps {
			if n := len(vs); n > 0 {
				dst := strSlab[:n:n]
				copy(dst, vs)
				strSlab = strSlab[n:]
				c.HeaderRegexps[k] = dst
			} else {
				c.HeaderRegexps[k] = make([]string, 0)
			}
		}
	}

	totalArgs := 0
	for _, p := range r.Predicates {
		totalArgs += len(p.Args)
	}
	for _, f := range r.Filters {
		totalArgs += len(f.Args)
	}
	var argsSlab []interface{}
	if totalArgs > 0 {
		argsSlab = make([]interface{}, totalArgs)
	}

	if len(r.Predicates) > 0 {
		c.Predicates = make([]*Predicate, len(r.Predicates))
		predSlab := make([]Predicate, len(r.Predicates))
		for i, p := range r.Predicates {
			predSlab[i] = *p
			if n := len(p.Args); n > 0 {
				args := argsSlab[:n:n]
				copy(args, p.Args)
				predSlab[i].Args = args
				argsSlab = argsSlab[n:]
			} else {
				predSlab[i].Args = make([]interface{}, 0)
			}
			c.Predicates[i] = &predSlab[i]
		}
	}

	if len(r.Filters) > 0 {
		c.Filters = make([]*Filter, len(r.Filters))
		filterSlab := make([]Filter, len(r.Filters))
		for i, f := range r.Filters {
			filterSlab[i] = *f
			if n := len(f.Args); n > 0 {
				args := argsSlab[:n:n]
				copy(args, f.Args)
				filterSlab[i].Args = args
				argsSlab = argsSlab[n:]
			} else {
				filterSlab[i].Args = make([]interface{}, 0)
			}
			c.Filters[i] = &filterSlab[i]
		}
	}

	if len(r.LBEndpoints) > 0 {
		c.LBEndpoints = make([]*LBEndpoint, len(r.LBEndpoints))
		copy(c.LBEndpoints, r.LBEndpoints)
	}

	return &c
}

// BackendTypeFromString parses the string representation of a backend type definition.
func BackendTypeFromString(s string) (BackendType, error) {
	switch s {
	case "", "network":
		return NetworkBackend, nil
	case "shunt":
		return ShuntBackend, nil
	case "loopback":
		return LoopBackend, nil
	case "dynamic":
		return DynamicBackend, nil
	case "lb":
		return LBBackend, nil
	case "forward":
		return ForwardBackend, nil
	default:
		return -1, fmt.Errorf("unsupported backend type: %s", s)
	}
}

// String returns the string representation of a backend type definition.
func (t BackendType) String() string {
	switch t {
	case NetworkBackend:
		return "network"
	case ShuntBackend:
		return "shunt"
	case LoopBackend:
		return "loopback"
	case DynamicBackend:
		return "dynamic"
	case LBBackend:
		return "lb"
	case ForwardBackend:
		return "forward"
	default:
		return "unknown"
	}
}

func getStringArg1(p *Predicate) (string, error) {
	if len(p.Args) == 1 {
		if sa, ok := p.Args[0].(string); ok {
			return sa, nil
		}
	}
	return "", fmt.Errorf("%s predicate expects 1 string argument", p.Name)
}

func getStringArg2(p *Predicate) (string, string, error) {
	if len(p.Args) == 2 {
		if sa0, ok := p.Args[0].(string); ok {
			if sa1, ok := p.Args[1].(string); ok {
				return sa0, sa1, nil
			}
		}
	}
	return "", "", fmt.Errorf("%s predicate expects 2 string arguments", p.Name)
}

// Checks and sets the different predicates taken from the yacc result.
// As the syntax is getting stabilized, this logic soon should be defined as
// yacc rules. (https://github.com/zalando/skipper/issues/89)
func applyPredicates(route *Route, proute *parsedRoute) error {
	var (
		hostCount         int
		pathRegexpCount   int
		headerCount       int
		headerRegexpCount int
		customPredCount   int
	)

	for _, p := range proute.predicates {
		switch p.Name {
		case "Path", "Method", "*", "Any":
		case "Host":
			hostCount++
		case "PathRegexp":
			pathRegexpCount++
		case "Header":
			headerCount++
		case "HeaderRegexp":
			headerRegexpCount++
		default:
			customPredCount++
		}
	}

	if n := hostCount + pathRegexpCount; n > 0 {
		strSlab := make([]string, 0, n)
		if hostCount > 0 {
			route.HostRegexps = strSlab[:0:hostCount]
			strSlab = strSlab[hostCount:hostCount:n]
		}
		if pathRegexpCount > 0 {
			route.PathRegexps = strSlab[:0:pathRegexpCount]
		}
	}
	if headerCount > 0 {
		route.Headers = make(map[string]string, headerCount)
	}
	if headerRegexpCount > 0 {
		route.HeaderRegexps = make(map[string][]string, headerRegexpCount)
	}
	if customPredCount > 0 {
		route.Predicates = make([]*Predicate, 0, customPredCount)
	}

	var (
		err       error
		arg0      string
		arg1      string
		pathSet   bool
		methodSet bool
	)

	for _, p := range proute.predicates {
		switch p.Name {
		case "Path":
			if pathSet {
				return errDuplicatePathTreePredicate
			}

			if arg0, err = getStringArg1(p); err == nil {
				route.Path = arg0
				pathSet = true
			}
		case "Host":
			if arg0, err = getStringArg1(p); err == nil {
				route.HostRegexps = append(route.HostRegexps, arg0)
			}
		case "PathRegexp":
			if arg0, err = getStringArg1(p); err == nil {
				route.PathRegexps = append(route.PathRegexps, arg0)
			}
		case "Method":
			if methodSet {
				return errDuplicateMethodPredicate
			}

			if arg0, err = getStringArg1(p); err == nil {
				route.Method = arg0
				methodSet = true
			}
		case "HeaderRegexp":
			if arg0, arg1, err = getStringArg2(p); err == nil {
				route.HeaderRegexps[arg0] = append(route.HeaderRegexps[arg0], arg1)
			}
		case "Header":
			if arg0, arg1, err = getStringArg2(p); err == nil {
				if _, ok := route.Headers[arg0]; ok {
					return fmt.Errorf(duplicateHeaderPredicateErrorFmt, arg0)
				}

				route.Headers[arg0] = arg1
			}
		case "*", "Any":
			// void
		default:
			route.Predicates = append(route.Predicates, p)
		}

		if err != nil {
			return fmt.Errorf("invalid route %q: %w", proute.id, err)
		}
	}

	return nil
}

func validateLBEndpointScheme(e string) (string, error) {
	var scheme string
	switch {
	case strings.HasPrefix(e, "http://"):
		scheme = "http"
	case strings.HasPrefix(e, "https://"):
		scheme = "https"
	}
	if scheme != "" && len(e) > len(scheme)+3 {
		valid := true
		inHost := true
		inPort := false
		for i := len(scheme) + 3; i < len(e); i++ {
			c := e[i]
			if c <= 0x20 || c >= 0x7f || c == '#' || c == '%' || c == '[' || c == ']' {
				valid = false
				break
			}
			if inHost {
				if c == '/' || c == '?' {
					inHost = false
					inPort = false
				} else if c == ':' {
					if inPort {
						valid = false
						break
					}
					inPort = true
				} else if inPort && (c < '0' || c > '9') {
					valid = false
					break
				}
			}
		}
		if valid {
			return scheme, nil
		}
	}

	eu, err := url.ParseRequestURI(e)
	if err != nil {
		return "", err
	}
	return eu.Scheme, nil
}

// Converts a parsing route objects to the exported route definition with
// pre-processed but not validated matchers.
func initRouteDefinition(rd *Route, r *parsedRoute) error {
	if len(r.lbEndpoints) > 0 {
		scheme := ""
		for _, e := range r.lbEndpoints {
			es, err := validateLBEndpointScheme(e)
			if err != nil {
				return err
			}

			if scheme != "" && scheme != es {
				return errMixedProtocols
			}

			scheme = es
		}
	}

	rd.Id = r.id
	rd.Filters = r.filters
	rd.Shunt = r.shunt
	rd.Backend = r.backend
	rd.LBAlgorithm = r.lbAlgorithm
	rd.LBEndpoints = NewLBEndpoints(r.lbEndpoints)

	switch {
	case r.shunt:
		rd.BackendType = ShuntBackend
	case r.loopback:
		rd.BackendType = LoopBackend
	case r.dynamic:
		rd.BackendType = DynamicBackend
	case r.lbBackend:
		rd.BackendType = LBBackend
	case r.forward:
		rd.BackendType = ForwardBackend
	default:
		rd.BackendType = NetworkBackend
	}

	return applyPredicates(rd, r)
}

type eskipLexParser struct {
	lexer  eskipLex
	parser eskipParserImpl
}

func (lp *eskipLexParser) reset() {
	lp.lexer.reset()
	lp.parser = eskipParserImpl{}
}

var parserPool = sync.Pool{
	New: func() interface{} {
		return new(eskipLexParser)
	},
}

func parseDocument(code string) ([]*parsedRoute, error) {
	routes, _, _, err := parse(start_document, code)
	return routes, err
}

func parsePredicates(code string) ([]*Predicate, error) {
	_, predicates, _, err := parse(start_predicates, code)
	return predicates, err
}

func parseFilters(code string) ([]*Filter, error) {
	_, _, filters, err := parse(start_filters, code)
	return filters, err
}

func parse(start int, code string) ([]*parsedRoute, []*Predicate, []*Filter, error) {
	lp := parserPool.Get().(*eskipLexParser)
	defer func() {
		lp.reset()
		parserPool.Put(lp)
	}()

	lexer := &lp.lexer
	lexer.init(start, code)

	lp.parser.Parse(lexer)

	// Do not return lexer to avoid reading lexer fields after returning eskipLexParser to the pool.
	// Let the caller decide which of return values to use based on the start token.
	return lexer.routes, lexer.predicates, lexer.filters, lexer.err
}

// Parse a route expression or a routing document to a set of route definitions.
func Parse(code string) ([]*Route, error) {
	parsedRoutes, err := parseDocument(code)
	if err != nil {
		return nil, err
	}

	routeDefinitions := make([]*Route, len(parsedRoutes))
	if len(parsedRoutes) == 0 {
		return routeDefinitions, nil
	}
	routes := make([]Route, len(parsedRoutes))
	for i, r := range parsedRoutes {
		if err := initRouteDefinition(&routes[i], r); err != nil {
			return nil, err
		}

		routeDefinitions[i] = &routes[i]
	}

	return routeDefinitions, nil
}

// MustParse parses a route expression or a routing document to a set of route definitions and
// panics in case of error
func MustParse(code string) []*Route {
	r, err := Parse(code)
	if err != nil {
		panic(err)
	}
	return r
}

// MustParsePredicates parses a set of predicates (combined by '&&') into
// a list of parsed predicate definitions and panics in case of error
func MustParsePredicates(s string) []*Predicate {
	p, err := ParsePredicates(s)
	if err != nil {
		panic(err)
	}
	return p
}

// MustParseFilters parses a set of filters (combined by '->') into
// a list of parsed filter definitions and panics in case of error
func MustParseFilters(s string) []*Filter {
	p, err := ParseFilters(s)
	if err != nil {
		panic(err)
	}
	return p
}

// ParseFilters parses a filter chain into a list of parsed filter definitions.
func ParseFilters(f string) ([]*Filter, error) {
	f = strings.TrimSpace(f)
	if f == "" {
		return nil, nil
	}

	return parseFilters(f)
}

// ParsePredicates parses a set of predicates (combined by '&&') into
// a list of parsed predicate definitions.
func ParsePredicates(p string) ([]*Predicate, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return nil, nil
	}

	rs, err := parsePredicates(p)
	if err != nil {
		return nil, err
	}

	if len(rs) == 0 {
		return nil, nil
	}

	ps := make([]*Predicate, 0, len(rs))
	for _, p := range rs {
		if p.Name != "*" {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		ps = nil
	}

	return ps, nil
}

const (
	randomIdLength = 16
	// does not contain underscore to produce compatible output with previously used flow id generator
	alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

// GenerateIfNeeded generates a weak random id for a route if
// it doesn't have one.
//
// Deprecated: do not use, generate valid route id that matches [a-zA-Z_] yourself.
func GenerateIfNeeded(existingId string) string {
	if existingId != "" {
		return existingId
	}

	var sb strings.Builder
	sb.WriteString("route")

	for i := 0; i < randomIdLength; i++ {
		ai := rand.IntN(len(alphabet)) // #nosec
		sb.WriteByte(alphabet[ai])
	}

	return sb.String()
}
