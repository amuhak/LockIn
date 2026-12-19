package vision

import (
	"regexp"
	"strings"
)

// strictSuffix is appended to the prompt when a page's first transcription looked like a
// placeholder.
const strictSuffix = " Your previous transcription of this page was incomplete: it used placeholders (such as $$...$$, $...$, \\ldots or [...]) or left content out. " +
	"Transcribe every symbol, number, equation and matrix entry exactly as shown, writing out every row and column of every matrix. " +
	"Never abbreviate, elide or summarize, and never output a placeholder in place of content."

var (
	displayMathRe = regexp.MustCompile(`(?s)\$\$(.*?)\$\$`)
	inlineMathRe  = regexp.MustCompile(`(?:^|[^\\$])\$([^$\n]*)\$`)
	bracketEllRe  = regexp.MustCompile(`(?m)^\s*[\[(]\s*(?:\.{2,}|\x{2026})\s*[\])]\s*$`)
	omittedRe     = regexp.MustCompile(`(?i)\bomitted for brevity\b|\bcontent (?:omitted|truncated|not shown)\b|\brest of (?:the )?(?:page|content|text) (?:omitted|truncated)|[\[(]\s*(?:content|text|math|equations?|matrix)\s+(?:omitted|truncated|here)\s*[\])]`)
	// Horizontal ellipses (what a model writes instead of the real content) vs. the vertical and
	// diagonal ones, which legitimately stand alone ("$\vdots$" between lines of a derivation).
	mathEllipsisRe = regexp.MustCompile(`\.{2,}|\x{2026}|\x{22ef}|\\(?:ldots|cdots|dots[a-z]*|ldotp|cdotp|hdots)`)
	mathDotsRe     = regexp.MustCompile(`\\(?:vdots|ddots|iddots)|\x{22ee}|\x{22f1}`)
	// Layout commands that carry no content of their own.
	mathLayoutRe = regexp.MustCompile(`\\(?:left|right|bigg?[lr]?|begin\{[^}]*\}|end\{[^}]*\}|quad|qquad|,|;|:|!|\\)|[\s&{}()\[\]|.,;:?*_^]+`)
)

// emptyMath reports whether a math body is only ellipses (at least one horizontal one) and
// layout, i.e. a placeholder rather than an equation. "$-$", "$=$" and a lone "$\vdots$" are real.
func emptyMath(body string) bool {
	if !mathEllipsisRe.MatchString(body) {
		return false
	}
	body = mathEllipsisRe.ReplaceAllString(body, "")
	body = mathDotsRe.ReplaceAllString(body, "")
	body = mathLayoutRe.ReplaceAllString(body, "")
	return strings.TrimSpace(body) == ""
}

// LooksPlaceholder reports whether a transcription contains a placeholder where content should
// be: a display block ($$...$$) or a matrix holding nothing but ellipses, a lone [...] line, or an
// "omitted" note. An inline "$\ldots$" among other content is ordinary notation ("$x_1, \ldots,
// x_n$"), and an empty page is not flagged: blank pages and logo slides are legitimately empty.
// The reason is empty when the page looks real.
func LooksPlaceholder(md string) (bool, string) {
	for _, m := range displayMathRe.FindAllStringSubmatch(md, -1) {
		if emptyMath(m[1]) {
			return true, "placeholder math block"
		}
	}
	// Display math is blanked before the inline pass so its delimiters are not re-paired.
	rest := displayMathRe.ReplaceAllString(md, " ")
	for _, m := range inlineMathRe.FindAllStringSubmatch(rest, -1) {
		if strings.Contains(m[1], `\begin{`) && emptyMath(m[1]) {
			return true, "placeholder matrix"
		}
	}
	if bracketEllRe.MatchString(md) {
		return true, "[...] placeholder"
	}
	if omittedRe.MatchString(md) {
		return true, "content omitted note"
	}
	return false, ""
}
