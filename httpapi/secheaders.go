package httpapi

import (
	"net/http"

	"github.com/infodancer/web/httpsec"
)

// securityHeaderConfig is the security header set the daemon sends on every
// response. It is httpsec's strict default with one change, and the change is
// a tightening: the default Content-Security-Policy allows a page to load its
// own scripts, styles and images, and the daemon serves no pages -- every body
// is JSON, an event stream, or text -- so its policy allows nothing at all. If
// a response is ever rendered as a document (a browser pointed at an API URL,
// or a content-type mistake), it can run nothing, load nothing, and be framed
// by nothing.
//
// Strict-Transport-Security is sent even when the daemon is serving plain HTTP
// behind --tls-disabled. A browser ignores it there, by specification, so it
// costs nothing; and it means the header is present whenever TLS is, with no
// second code path that could forget it.
func securityHeaderConfig() httpsec.HeaderConfig {
	policy := httpsec.DefaultPolicy()
	for _, directive := range []string{
		"default-src", "script-src", "style-src", "img-src", "font-src",
		"connect-src", "form-action", "base-uri",
	} {
		policy.Set(directive, "'none'")
	}
	return httpsec.HeaderConfig{Policy: policy}
}

// SecurityHeaders returns the security headers Mount sets on every response,
// name to exact value. It is computed by the code that sets them, so a checker
// given this map cannot disagree with the daemon.
func SecurityHeaders() map[string]string {
	return securityHeaderConfig().Expected()
}

// withSecurityHeaders sets the headers before next runs, so they are on every
// response including errors and the mux's own 404.
func withSecurityHeaders(next http.Handler) http.Handler {
	return httpsec.Headers(securityHeaderConfig())(next)
}
