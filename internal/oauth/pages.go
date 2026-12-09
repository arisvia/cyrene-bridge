package oauth

import (
	"fmt"
	"net/http"
)

// The pairing pages are the only HTML an unauthenticated browser ever sees.
// They deliberately show nothing but the pairing code: no version, no host
// name, no workspace list, no connection count (docs/PROTOCOL.md §4.3).

const pageHeaders = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

func setPageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", pageHeaders)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store, max-age=0")
	h.Set("Pragma", "no-cache")
}

const pageStyle = `
body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;line-height:1.6;color:#1a1a1a}
h1{font-size:1.15rem;margin:0 0 .75rem}
code{display:block;font-size:1.25rem;letter-spacing:.06em;padding:.9rem 1rem;margin:1rem 0;background:#f4f4f5;border:1px solid #e4e4e7;border-radius:.5rem;word-break:break-all;user-select:all}
.muted{color:#666;font-size:.9rem}
`

// writeClosedPage is shown while the pairing window is shut. No record was
// created for this request.
func writeClosedPage(w http.ResponseWriter) {
	setPageHeaders(w)
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>不接受新连接</title><style>`+pageStyle+`</style></head>
<body><h1>此桥接器当前不接受新连接</h1>
<p>请在本机的 Cyrene Bridge 面板里打开「允许新连接配对」，然后重新发起连接。</p>
<p class="muted">如果你就是本机主人：窗口默认关闭，每次只能手动开启几分钟。</p>
</body></html>`)
}

// writeWaitingPage shows the one-time pairing code and polls for approval
// every 4 seconds. An empty code means "still waiting, keep this page".
func writeWaitingPage(w http.ResponseWriter, pairingCode string) {
	setPageHeaders(w)
	w.WriteHeader(http.StatusOK)
	if pairingCode == "" {
		fmt.Fprint(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="4">
<title>等待批准</title><style>`+pageStyle+`</style></head>
<body><h1>等待本机批准</h1><p class="muted">请在 Cyrene Bridge 面板中确认配对码。</p></body></html>`)
		return
	}
	fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="4;url=?pair=%s">
<title>等待批准</title><style>`+pageStyle+`</style></head>
<body><h1>等待本机批准</h1>
<p>请在 Cyrene Bridge 面板中确认下面这串配对码：</p>
<code>%s</code>
<p class="muted">批准后本页会自动跳转。配对码 10 分钟内有效。</p>
</body></html>`, pairingCode, pairingCode)
}
