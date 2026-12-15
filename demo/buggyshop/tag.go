package buggyshop

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type tagKey struct{}

// withRequestTag returns the request's context with the comment that tag adds
// to every query. It must run after routing, when r.Pattern is known.
func withRequestTag(r *http.Request) context.Context {
	id := r.Header.Get("X-Request-ID")
	if id == "" {
		id = rand.Text()
	}
	_, route, _ := strings.Cut(r.Pattern, " ") // "POST /path" -> "/path"
	// PathEscape also escapes ' and *, so a client-supplied ID can't end the
	// value or the comment.
	comment := fmt.Sprintf("/*route='%s',req='%s'*/", url.PathEscape(route), url.PathEscape(id))
	return context.WithValue(r.Context(), tagKey{}, comment)
}

// tag appends the request's sqlcommenter-style comment to a query, which is how
// Interleave knows the request a statement belongs to.
func tag(ctx context.Context, sql string) string {
	comment, _ := ctx.Value(tagKey{}).(string)
	return sql + " " + comment
}
