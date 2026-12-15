package buggyshop

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// tagFor sends a request through the middleware and returns the tagged SQL.
func tagFor(t *testing.T, requestID string) string {
	t.Helper()
	var got string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/coupons/redeem", func(_ http.ResponseWriter, r *http.Request) {
		got = tag(withRequestTag(r), "SELECT 1")
	})
	req := httptest.NewRequest("POST", "/v1/coupons/redeem", nil)
	if requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}
	mux.ServeHTTP(httptest.NewRecorder(), req)
	return got
}

func TestTag(t *testing.T) {
	want := `SELECT 1 /*route='%2Fv1%2Fcoupons%2Fredeem',req='a81f'*/`
	if got := tagFor(t, "a81f"); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// The request ID comes from the client, so it must not be able to end the comment.
func TestTagEscapesHostileRequestID(t *testing.T) {
	got := tagFor(t, `x'*/; DROP TABLE coupons; --`)
	if strings.Count(got, "*/") != 1 || !strings.HasSuffix(got, "*/") || strings.Count(got, "'") != 4 {
		t.Errorf("request ID escaped the comment: %s", got)
	}
}

func TestTagGeneratesMissingRequestID(t *testing.T) {
	a, b := tagFor(t, ""), tagFor(t, "")
	if a == b || strings.Contains(a, "req=''") {
		t.Errorf("want two different generated IDs, got %s and %s", a, b)
	}
}
