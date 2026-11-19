package net

import (
	"net/http"
	"path"
	"strings"

	"github.com/zalando/skipper/logging"
)

// normalizePath strips semicolon parameters from dot-segments
// (matching Envoy's strip_dotdot_segments_with_parameters) and cleans the path.
func normalizePath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	segments := strings.Split(p, "/")
	for i, seg := range segments {
		if strings.HasPrefix(seg, "..;") {
			segments[i] = ".."
		} else if strings.HasPrefix(seg, ".;") {
			segments[i] = "."
		}
	}

	lastSeg := segments[len(segments)-1]
	trailingSlash := strings.HasSuffix(p, "/") || lastSeg == "." || lastSeg == ".."

	cleaned := path.Clean(strings.Join(segments, "/"))
	if trailingSlash && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

type PathPatch struct {
	Enabled bool
	Handler http.Handler
	Log     logging.Logger
}

func (ph *PathPatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	normalized := normalizePath(r.URL.Path)
	if normalized != r.URL.Path {
		if ph.Log != nil {
			ph.Log.Infof("Normalized path %q to %q", r.URL.Path, normalized)
		}
		r.URL.Path = normalized
		// Crucial: clear RawPath so httputil.ReverseProxy uses the new Path
		// instead of forwarding an unnormalized RawPath (e.g., "..%3bx").
		r.URL.RawPath = ""
	}
	ph.Handler.ServeHTTP(w, r)
}
