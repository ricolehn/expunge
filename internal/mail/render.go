package mail

import (
	"fmt"
	"html"
	"strings"
	"unicode/utf8"

	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
)

// Mail programs understand only a small part of what browsers do: tables
// instead of modern layout, and styles on every single element. The classes
// are only for dark mode.
//
// Every distance is a multiple of 8, and every block ends with the same one.
const (
	ink    = "#14201b"
	quiet  = "#55655e"
	line   = "#dfe7e3"
	accent = "#0b7a5b"
	font   = "font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;"
	gap    = 24
)

// color is the same for an answer on every page and in every email.
var color = map[results.Answer]string{results.Gone: "#0b7a5b", results.Yours: "#c97a00", results.Refused: "#c0392f", results.Unclear: "#aab7b1"}

// doc collects the blocks of an email and renders them as text and as HTML,
// so that both versions always say the same.
type doc struct {
	text, html strings.Builder
	badge      string // a remark above everything, for tests and examples
	preview    string // what mail programs show next to the subject
}

func esc(s string) string { return html.EscapeString(s) }

// block is a row of the card.
func (d *doc) block(format string, args ...any) {
	fmt.Fprintf(&d.html, `<tr><td style="padding:0 0 %dpx">`, gap)
	fmt.Fprintf(&d.html, format, args...)
	d.html.WriteString("</td></tr>\n")
}

func (d *doc) title(s string) {
	d.text.WriteString(s + "\n" + strings.Repeat("=", utf8.RuneCountInString(s)) + "\n\n")
	d.block(`<h1 class="ink" style="margin:0;%sfont-size:28px;line-height:34px;font-weight:700;letter-spacing:-.4px;color:%s">%s</h1>`, font, ink, esc(s))
}

func (d *doc) p(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	d.text.WriteString(s + "\n\n")
	d.block(`<p class="ink" style="margin:0;%sfont-size:16px;line-height:24px;color:%s">%s</p>`, font, ink, esc(s))
}

// small is a paragraph that not everybody has to read.
func (d *doc) small(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	d.text.WriteString(s + "\n\n")
	d.block(`<p class="quiet" style="margin:0;%sfont-size:14px;line-height:21px;color:%s">%s</p>`, font, quiet, esc(s))
}

func (d *doc) h(s string) {
	d.text.WriteString(s + "\n" + strings.Repeat("-", utf8.RuneCountInString(s)) + "\n\n")
	fmt.Fprintf(&d.html, `<tr><td class="line" style="padding:%dpx 0 8px;border-top:1px solid %s"><h2 class="ink" style="margin:0;%sfont-size:18px;line-height:24px;font-weight:700;color:%s">%s</h2></td></tr>`+"\n", gap, line, font, ink, esc(s))
}

// box is a heading with a paragraph on a tinted background.
func (d *doc) box(title, text string) {
	d.text.WriteString(title + "\n" + strings.Repeat("-", utf8.RuneCountInString(title)) + "\n\n" + text + "\n\n")
	d.block(`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0"><tr><td class="tint" style="padding:16px;background-color:#edf5f1;border-radius:12px">`+
		`<p class="ink" style="margin:0 0 8px;%[1]sfont-size:16px;line-height:24px;font-weight:700;color:%[2]s">%[3]s</p><p class="ink" style="margin:0;%[1]sfont-size:15px;line-height:23px;color:%[2]s">%[4]s</p></td></tr></table>`,
		font, ink, esc(title), esc(text))
}

func (d *doc) button(label, url string) {
	d.text.WriteString(label + ":\n" + url + "\n\n")
	d.block(`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0"><tr><td class="button" align="center" bgcolor="%[1]s" style="background-color:%[1]s;border-radius:12px">`+
		`<a href="%[2]s" class="label" style="display:block;padding:16px 24px;%[3]sfont-size:17px;line-height:24px;font-weight:700;color:#ffffff;text-decoration:none">%[4]s</a></td></tr></table>`+
		`<p class="quiet" style="margin:8px 0 0;%[3]sfont-size:13px;line-height:20px;color:%[5]s;text-align:center;word-break:break-all">or open <a href="%[2]s" class="quiet" style="color:%[5]s">%[2]s</a></p>`,
		accent, esc(url), font, esc(label), quiet)
}

// hero is the most important number.
func (d *doc) hero(number, of, text string) {
	d.text.WriteString(strings.TrimSpace(number+" "+of) + " " + text + "\n\n")
	if of != "" {
		of = `<span class="quiet" style="font-size:20px;font-weight:400;letter-spacing:0;color:` + quiet + `"> ` + esc(of) + `</span>`
	}
	d.block(`<p class="accent" style="margin:0;%[1]sfont-size:56px;line-height:60px;font-weight:700;letter-spacing:-2px;color:%[2]s">%[3]s%[4]s</p><p class="ink" style="margin:4px 0 0;%[1]sfont-size:18px;line-height:26px;font-weight:600;color:%[5]s">%[6]s</p>`,
		font, accent, esc(number), of, ink, esc(text))
}

// steps are numbered lines.
func (d *doc) steps(rows [][2]string) {
	var b strings.Builder
	for i, r := range rows {
		d.text.WriteString(fmt.Sprintf("%d. %s: %s\n", i+1, r[0], r[1]))
		pad := 16
		if i == len(rows)-1 {
			pad = 0
		}
		fmt.Fprintf(&b, `<tr><td width="32" valign="top" style="padding:0 16px %[1]dpx 0"><div class="tint accent" style="width:32px;height:32px;border-radius:16px;background-color:#edf5f1;%[2]sfont-size:15px;line-height:32px;font-weight:700;text-align:center;color:%[3]s">%[4]d</div></td>`+
			`<td valign="top" style="padding:0 0 %[1]dpx"><p class="ink" style="margin:0;%[2]sfont-size:16px;line-height:24px;font-weight:700;color:%[5]s">%[6]s</p><p class="quiet" style="margin:0;%[2]sfont-size:15px;line-height:22px;color:%[7]s">%[8]s</p></td></tr>`,
			pad, font, accent, i+1, ink, esc(r[0]), quiet, esc(r[1]))
	}
	d.text.WriteString("\n")
	d.block(`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0">%s</table>`, b.String())
}

// answers is the bar with its numbers. The text version doesn't need it: the
// table has the same numbers.
func (d *doc) answers(s results.Section) {
	if s.Total == 0 {
		return
	}
	var bar, rows strings.Builder
	left := 100
	for i, a := range results.Answers {
		n := s.Count(a)
		if n > 0 {
			width := max(2, n*100/s.Total)
			if i == len(results.Answers)-1 {
				width = max(2, left)
			}
			left -= width
			fmt.Fprintf(&bar, `<td class="%s" width="%d%%" bgcolor="%s" style="height:16px;font-size:0;line-height:16px;background-color:%s;border-right:2px solid #ffffff">&nbsp;</td>`, a, width, color[a], color[a])
		}
		fmt.Fprintf(&rows, `<tr><td class="line" width="24" style="padding:12px 0;border-bottom:1px solid %[1]s"><div class="%[2]s" style="width:12px;height:12px;border-radius:6px;background-color:%[3]s;font-size:0;line-height:12px">&nbsp;</div></td>`+
			`<td class="line ink" style="padding:12px 8px 12px 0;border-bottom:1px solid %[1]s;%[4]sfont-size:16px;line-height:24px;color:%[5]s">%[6]s</td>`+
			`<td class="line ink" align="right" style="padding:12px 0;border-bottom:1px solid %[1]s;%[4]sfont-size:18px;line-height:24px;font-weight:700;color:%[5]s">%[7]d</td></tr>`,
			line, a, color[a], font, ink, esc(a.Title(true)), n)
	}
	d.block(`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" class="bar" style="border-radius:8px;overflow:hidden;table-layout:fixed"><tr>%s</tr></table>`+
		`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="margin:8px 0 0">%s</table>`, bar.String(), rows.String())
}

func (d *doc) table(rows [][2]string) {
	wide := 0
	for _, r := range rows {
		wide = max(wide, utf8.RuneCountInString(r[0]))
	}
	var b strings.Builder
	for i, r := range rows {
		d.text.WriteString(r[0] + ":" + strings.Repeat(" ", wide-utf8.RuneCountInString(r[0])) + fmt.Sprintf("%6s\n", r[1]))
		weight := "400"
		if i == 0 {
			weight = "700"
		}
		fmt.Fprintf(&b, `<tr><td class="line ink" style="padding:8px 8px 8px 0;border-bottom:1px solid %[1]s;%[2]sfont-size:15px;line-height:22px;font-weight:%[3]s;color:%[4]s">%[5]s</td>`+
			`<td class="line ink" align="right" style="padding:8px 0;border-bottom:1px solid %[1]s;%[2]sfont-size:15px;line-height:22px;font-weight:%[3]s;color:%[4]s">%[6]s</td></tr>`, line, font, weight, ink, esc(r[0]), esc(r[1]))
	}
	d.text.WriteString("\n")
	d.block(`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0">%s</table>`, b.String())
}

// names lists companies in one paragraph: a run with US companies has 800, and
// mail programs cut off long emails.
func (d *doc) names(items []results.Item) {
	names := make([]string, len(items))
	for i, it := range items {
		names[i] = it.Name
	}
	d.small("%s", strings.Join(names, ", "))
}

// links lists companies with the page where the person can go on alone. The
// lines are far enough apart for a finger, and short in the source, because
// there can be many.
func (d *doc) links(items []results.Item) {
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteString("<br>")
		}
		if it.URL == "" {
			d.text.WriteString("- " + it.Name + "\n")
			b.WriteString(esc(it.Name))
			continue
		}
		d.text.WriteString("- " + it.Name + ": " + it.URL + "\n")
		b.WriteString(`<a href="` + esc(it.URL) + `" style="color:` + accent + `">` + esc(it.Name) + "</a>")
	}
	d.text.WriteString("\n")
	d.block(`<p class="ink" style="margin:0;%sfont-size:15px;line-height:36px;font-weight:600;color:%s">%s</p>`, font, ink, b.String())
}

// letter is somebody else's text, word for word.
func (d *doc) letter(s string) {
	d.text.WriteString(s + "\n\n")
	d.block(`<div class="ink line" style="padding:16px;border:1px solid %s;border-radius:12px;%sfont-size:14px;line-height:21px;color:%s">%s</div>`, line, font, ink, strings.ReplaceAll(esc(strings.TrimSpace(s)), "\n", "<br>"))
}

// Outlook on Windows ignores max-width, so it gets a table with a fixed one.
const page = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<meta name="supported-color-schemes" content="light dark">
<meta name="format-detection" content="telephone=no,date=no,address=no,email=no">
<title>%[1]s</title>
<style>
:root{color-scheme:light dark;supported-color-schemes:light dark}
body{margin:0;padding:0;-webkit-text-size-adjust:100%%}
a{color:#0b7a5b}
@media (min-width:600px){.card{padding:40px 40px 16px!important}.outer{padding:40px 16px!important}}
@media (prefers-color-scheme:dark){
.page{background-color:#0e1412!important}
.card{background-color:#17201d!important}
.ink{color:#e8efec!important}
.quiet{color:#a3b4ad!important}
.line{border-color:#2f3d37!important}
.tint{background-color:#1f2d28!important}
.accent,a{color:#4fd0a0!important}
.button{background-color:#3cc08f!important}
.button .label{color:#06251a!important}
.badge{background-color:#4a3a10!important;color:#ffe2a0!important}
.bar td{border-color:#17201d!important}
.gone{background-color:#2ba67a!important}
.yours{background-color:#c49400!important}
.refused{background-color:#d04242!important}
.unclear{background-color:#5f6f68!important}
}
</style>
</head>
<body class="page" style="margin:0;padding:0;background-color:#eef3f1">
<div style="display:none;max-height:0;overflow:hidden;opacity:0;font-size:1px;line-height:1px;color:#eef3f1">%[2]s</div>
<table role="presentation" class="page" width="100%%" cellpadding="0" cellspacing="0" border="0" bgcolor="#eef3f1" style="background-color:#eef3f1"><tr><td class="outer" align="center" style="padding:16px 8px">
<!--[if mso]><table role="presentation" width="560" cellpadding="0" cellspacing="0" border="0"><tr><td><![endif]-->
<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="max-width:560px;margin:0 auto">
<tr><td align="left" style="padding:8px 16px 16px">
<table role="presentation" cellpadding="0" cellspacing="0" border="0"><tr>
<td width="32" height="32" class="button" align="center" bgcolor="#0b7a5b" style="background-color:#0b7a5b;border-radius:8px"><div class="label" style="width:32px;%[3]sfont-size:18px;line-height:32px;font-weight:700;color:#ffffff">&#10003;</div></td>
<td class="ink" style="padding:0 0 0 8px;%[3]sfont-size:18px;line-height:32px;font-weight:700;color:#14201b">Expunge</td>
</tr></table>
</td></tr>
<tr><td class="card" bgcolor="#ffffff" style="padding:24px 24px 8px;background-color:#ffffff;border-radius:16px">
<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0">
%[4]s</table>
</td></tr>
<tr><td class="quiet" align="center" style="padding:24px 16px;%[3]sfont-size:13px;line-height:20px;color:#55655e">%[5]s</td></tr>
</table>
<!--[if mso]></td></tr></table><![endif]-->
</td></tr></table>
</body>
</html>
`

func (d *doc) message(subject, footer string) store.Message {
	text, top := strings.TrimSpace(d.text.String()), ""
	if d.badge != "" {
		text = "*** " + d.badge + " ***\n\n" + text
		top = fmt.Sprintf(`<tr><td style="padding:0 0 %dpx"><p class="badge" style="margin:0;padding:8px 16px;background-color:#fff1cf;border-radius:12px;%sfont-size:14px;line-height:21px;font-weight:600;color:#6b4a00">%s</p></td></tr>`+"\n", gap, font, esc(d.badge))
	}
	preview := d.preview
	if preview == "" {
		preview = subject
	}
	return store.Message{
		Subject: subject,
		Text:    text + "\n\n-- \n" + footer + "\n",
		HTML:    fmt.Sprintf(page, esc(subject), esc(preview), font, top+d.html.String(), esc(footer)),
	}
}
