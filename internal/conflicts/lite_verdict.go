package conflicts

import (
	"regexp"
	"strconv"
	"strings"
)

// A review header is not evidence that its findings disagree. Compare only
// unqualified findings about the same subject, or scores on the same scale.
// Keep the full subject including ticket, revision and environment.
type liteReview struct {
	subject        string
	clean, finding bool
	metric         string
	score, outOf   int
}

var (
	reviewFinding = regexp.MustCompile(`^(?:found|identified|detected) (?:[1-9][0-9]{0,5}|a|an) (?:(?:minor|major|critical|blocking|serious) )?(?:issues?|bugs?|defects?)$`)
	reviewRating  = regexp.MustCompile(`^([a-z -]{0,48}score) ([0-9]{1,6})/([1-9][0-9]{0,5})$`)
)

func parseLiteReview(text string) *liteReview {
	if len(text) > 4096 || strings.HasSuffix(text, "?") {
		return nil
	}
	title, verdict, ok := strings.Cut(text, ": ")
	if !ok || strings.Contains(title, " — ") {
		title, verdict, ok = strings.Cut(text, " — ")
	}
	if !ok {
		return nil
	}
	var subject string
	switch {
	case strings.HasPrefix(title, "reviewed "):
		subject = strings.TrimPrefix(title, "reviewed ")
	case strings.HasPrefix(title, "review of "), strings.HasPrefix(title, "code review of "):
		subject = strings.TrimPrefix(strings.TrimPrefix(title, "code "), "review of ")
	case strings.HasSuffix(title, " assessment"):
		subject = title
	default:
		return nil
	}
	if subject == "" {
		return nil
	}
	r := &liteReview{subject: subject}
	// Don't turn "no issues found, except ..." into a clean bill of health.
	for _, qualifier := range []string{"except", "apart from", "aside from", "but ", "however", "unless", "other than"} {
		if strings.Contains(verdict, qualifier) {
			return r
		}
	}
	head, _, _ := strings.Cut(instructionHead(verdict), ", ")
	head, _, _ = strings.Cut(head, ": ")
	r.clean = head == "no issues found" || head == "found no issues" || head == "no issues"
	r.finding = reviewFinding.MatchString(head)
	if m := reviewRating.FindStringSubmatch(head); m != nil {
		r.score, _ = strconv.Atoi(m[2])
		r.outOf, _ = strconv.Atoi(m[3])
		if r.score <= r.outOf {
			r.metric = m[1]
		}
	}
	return r
}

func compareLiteReviews(a, b *liteReview) string {
	if a == nil || b == nil || a.subject != b.subject {
		return ""
	}
	switch {
	case a.clean && b.finding || b.clean && a.finding:
		return "one review found issues and the other found none for the same subject"
	case a.metric != "" && a.metric == b.metric && a.outOf == b.outOf && a.score != b.score:
		return "different scores for the same assessment and scale"
	}
	return ""
}
