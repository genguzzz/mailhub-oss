package main

import (
	"html"
	"regexp"
	"strings"
)

var (
	reKW = regexp.MustCompile(`(?i)(验证码|校验码|动态码|确认码|激活码|安全码|verification|verify|confirm(ation)?|one[- ]?time|otp|passcode|security code|login code|sign[- ]?in code|auth(entication)? code|\bcode\b|código|kod|bestätigungscode)`)
	// RE2 has no lookaround; boundaries are checked by hand in ExtractCode.
	reCand     = regexp.MustCompile(`\d{3}[ -]\d{3}|[A-Z0-9]{4,8}`)
	reYear     = regexp.MustCompile(`^(19|20)\d{2}$`)
	reDigits   = regexp.MustCompile(`^\d+$`)
	reHasDigit = regexp.MustCompile(`\d`)
	reShortAlp = regexp.MustCompile(`^[A-Z]+\d{1,2}$`)
	reStrong   = regexp.MustCompile(`(\*\*|：|:\s*)$`)

	reStyle   = regexp.MustCompile(`(?is)<(style|script)[^>]*>.*?</(style|script)>`)
	reBr      = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|tr|li|h\d)>`)
	reTag     = regexp.MustCompile(`<[^>]+>`)
	reSpaces  = regexp.MustCompile(`[ \t\r\f\v]+`)
	reBlank   = regexp.MustCompile(`\s*\n\s*`)
	reURL     = regexp.MustCompile(`https?://[^\s"'<>)\]]+`)
	reURLWant = regexp.MustCompile(`(?i)(verif|confirm|activat|validate|magic|token=|signin|login|auth|reset)`)
)

func StripHTML(s string) string {
	s = reStyle.ReplaceAllString(s, " ")
	s = reBr.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(strings.ReplaceAll(s, "&nbsp;", " "))
	s = strings.ReplaceAll(s, " ", " ")
	s = reSpaces.ReplaceAllString(s, " ")
	s = reBlank.ReplaceAllString(s, "\n")
	return strings.TrimSpace(s)
}

func isWordish(b byte, extra string) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || strings.IndexByte(extra, b) >= 0
}

func scoreCode(tok, ctx string) int {
	t := strings.NewReplacer(" ", "", "-", "").Replace(tok)
	if reYear.MatchString(t) || !reHasDigit.MatchString(t) || (reShortAlp.MatchString(t) && len(t) <= 5) {
		return -1
	}
	s := 0
	if reDigits.MatchString(t) {
		switch {
		case len(t) == 6:
			s += 3
		case len(t) >= 4 && len(t) <= 8:
			s += 2
		}
	} else {
		s++
	}
	if reKW.MatchString(ctx) {
		s += 4
	}
	return s
}

// ExtractCode returns the most likely verification code in subject+text, or "".
func ExtractCode(subject, text string) string {
	hay := subject + "\n" + text
	if len(hay) > 6000 {
		hay = hay[:6000]
	}
	best, bestScore := "", 0
	for _, m := range reCand.FindAllStringIndex(hay, -1) {
		st, en := m[0], m[1]
		if st > 0 && isWordish(hay[st-1], "-./:") {
			continue
		}
		if en < len(hay) && isWordish(hay[en], "-./:%") {
			// sentence punctuation ("code 123456.") is fine; "1.2.3" or "v2:" are not
			if !(strings.IndexByte(".:", hay[en]) >= 0 && (en+1 == len(hay) || !isWordish(hay[en+1], "-./:%"))) {
				continue
			}
		}
		before := hay[max(0, st-80):st]
		after := hay[en:min(len(hay), en+40)]
		s := scoreCode(hay[st:en], before+" "+after)
		if reStrong.MatchString(strings.TrimRight(before, " *")+"") || strings.HasSuffix(strings.TrimRight(before, " "), "**") {
			s++
		}
		if s >= 5 && s > bestScore {
			best, bestScore = strings.NewReplacer(" ", "", "-", "").Replace(hay[st:en]), s
		}
	}
	return best
}

func ExtractLinks(text, htmlBody string) []string {
	seen := map[string]bool{}
	var out []string
	for _, u := range reURL.FindAllString(htmlBody+"\n"+text, -1) {
		u = strings.ReplaceAll(u, "&amp;", "&")
		if !seen[u] && reURLWant.MatchString(u) {
			seen[u] = true
			out = append(out, u)
			if len(out) == 10 {
				break
			}
		}
	}
	return out
}
