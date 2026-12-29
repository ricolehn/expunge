package mail

import (
	"fmt"
	"html"
	"strings"
	"unicode/utf8"

	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
)

// doc collects the blocks of an email and renders them as text and as HTML,
// so that both versions always say the same.
type doc struct{ text, html strings.Builder }

func (d *doc) p(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	d.text.WriteString(s + "\n\n")
	d.html.WriteString(`<p style="margin:0 0 16px">` + html.EscapeString(s) + "</p>\n")
}

func (d *doc) h(s string) {
	d.text.WriteString(s + "\n" + strings.Repeat("-", utf8.RuneCountInString(s)) + "\n\n")
	d.html.WriteString(`<h2 style="font-size:17px;line-height:1.3;margin:28px 0 8px">` + html.EscapeString(s) + "</h2>\n")
}

func (d *doc) button(label, url string) {
	d.text.WriteString(label + ":\n" + url + "\n\n")
	u := html.EscapeString(url)
	d.html.WriteString(`<p style="margin:24px 0"><a href="` + u + `" style="display:inline-block;background:#0f6e56;color:#ffffff;text-decoration:none;font-weight:600;padding:12px 20px;border-radius:8px">` +
		html.EscapeString(label) + "</a></p>\n" + `<p class="quiet" style="margin:0 0 16px;font-size:13px">If the button doesn't work, open this link:<br><a href="` + u + `" style="word-break:break-all">` + u + "</a></p>\n")
}

func (d *doc) table(rows [][2]string) {
	wide := 0
	for _, r := range rows {
		wide = max(wide, utf8.RuneCountInString(r[0]))
	}
	d.html.WriteString(`<table role="presentation" cellpadding="0" cellspacing="0" style="width:100%;border-collapse:collapse;margin:0 0 16px">` + "\n")
	for i, r := range rows {
		d.text.WriteString(r[0] + ":" + strings.Repeat(" ", wide-utf8.RuneCountInString(r[0])) + fmt.Sprintf("%6s\n", r[1]))
		weight := ""
		if i == 0 {
			weight = ";font-weight:700"
		}
		d.html.WriteString(`<tr><td class="line" style="padding:8px 0` + weight + `">` + html.EscapeString(r[0]) + `</td><td class="line" style="padding:8px 0;text-align:right` + weight + `">` + html.EscapeString(r[1]) + "</td></tr>\n")
	}
	d.text.WriteString("\n")
	d.html.WriteString("</table>\n")
}

// names lists companies in one paragraph: a run with US companies has 800, and
// mail programs cut off long emails.
func (d *doc) names(items []results.Item) {
	names := make([]string, len(items))
	for i, it := range items {
		names[i] = it.Name
	}
	d.p("%s", strings.Join(names, ", "))
}

func (d *doc) links(items []results.Item) {
	d.html.WriteString(`<ul style="margin:0 0 16px;padding-left:20px">` + "\n")
	for _, it := range items {
		if it.URL == "" {
			d.text.WriteString("- " + it.Name + "\n")
			d.html.WriteString("<li>" + html.EscapeString(it.Name) + "</li>\n")
			continue
		}
		d.text.WriteString("- " + it.Name + ": " + it.URL + "\n")
		d.html.WriteString(`<li><a href="` + html.EscapeString(it.URL) + `">` + html.EscapeString(it.Name) + "</a></li>\n")
	}
	d.text.WriteString("\n")
	d.html.WriteString("</ul>\n")
}

const page = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>%s</title>
<style>
:root{color-scheme:light dark}
body{background:#f4f6f5;color:#1a2420}
.card{background:#ffffff}
.quiet{color:#5a6862}
.line{border-bottom:1px solid #dfe5e2}
a{color:#0f6e56}
@media (prefers-color-scheme:dark){
body{background:#101614!important;color:#e6ecea!important}
.card{background:#1a2320!important}
.quiet{color:#9fb0a9!important}
.line{border-bottom-color:#33403b!important}
a{color:#6fd0b2}
}
</style>
</head>
<body style="margin:0;padding:24px 12px;font:16px/1.55 system-ui,-apple-system,'Segoe UI',Roboto,Arial,sans-serif">
<div class="card" style="max-width:600px;margin:0 auto;padding:28px 24px;border-radius:12px">
<p style="margin:0 0 20px;font-weight:700">Expunge</p>
%s</div>
<p class="quiet" style="max-width:600px;margin:16px auto 0;font-size:13px;text-align:center">%s</p>
</body>
</html>
`

func (d *doc) message(subject, footer string) store.Message {
	return store.Message{
		Subject: subject,
		Text:    strings.TrimSpace(d.text.String()) + "\n\n-- \n" + footer + "\n",
		HTML:    fmt.Sprintf(page, html.EscapeString(subject), d.html.String(), html.EscapeString(footer)),
	}
}
