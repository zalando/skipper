package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestGHSA_gvc9_mxjr_vp5p(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("wrong request method: %s", r.Method)
		}
		if v := r.Header.Get("Connection"); v != "" {
			t.Errorf("expected Connection header to be removed, got: %q", v)
		}
		if v := r.Header.Get("X-Hop"); v != "" {
			t.Errorf("expected X-Hop header to be removed, got: %q", v)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	doc := fmt.Sprintf(`hop: Path("/hop") -> "%s"`, backend.URL)
	tp, err := newTestProxy(doc, HopHeadersRemoval)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.close()

	u, err := url.ParseRequestURI("http://backend/hop")
	if err != nil {
		t.Fatal(err)
	}

	r := &http.Request{
		URL:    u,
		Host:   "backend",
		Method: http.MethodGet,
		Header: http.Header{
			"Connection": []string{"X-Hop"},
			"X-Hop":      []string{"INJECTED"},
		},
	}
	w := httptest.NewRecorder()

	tp.proxy.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("wrong status: %d", w.Code)
	}
}
