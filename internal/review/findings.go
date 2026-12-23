package review

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// sections are the five headings the aggregated comment must use, in this
// order. The whole machine-readable side of quorum rests on this contract:
// findings.json is produced by counting bullets under these headings, and the
// fix pipeline decides whether to keep looping from those counts.
var sections = []string{"Summary", "Blockers", "Critical", "Suggestions", "Questions"}

// countedSections are the four that hold findings. Summary is prose.
var countedSections = []string{"Blockers", "Critical", "Suggestions", "Questions"}

// The prompts name the sections from the same lists: sectionHeadings as
// "## Summary, ## Blockers, ...", findingSections as "Blockers, ..., and
// Questions".
var (
	sectionHeadings = "## " + strings.Join(sections, ", ## ")
	findingSections = strings.Join(countedSections[:len(countedSections)-1], ", ") +
		", and " + countedSections[len(countedSections)-1]
)

// Findings is the machine-readable summary written next to the comment.
type Findings struct {
	Schema             int     `json:"schema"`
	PR                 int     `json:"pr"`
	HeadSHA            string  `json:"head_sha"`
	BaseSHA            string  `json:"base_sha"`
	ReviewersSucceeded int     `json:"reviewers_succeeded"`
	ReviewersRequested int     `json:"reviewers_requested"`
	Blockers           int     `json:"blockers"`
	Critical           int     `json:"critical"`
	Suggestions        int     `json:"suggestions"`
	Questions          int     `json:"questions"`
	CommentFile        string  `json:"comment_file"`
	Posted             bool    `json:"posted"`
	CommentURL         *string `json:"comment_url"`
}

// Blocking is the count that keeps the fix loop alive. Suggestions and
// Questions are handed to a fix round once but must never extend the loop:
// they are open-ended by nature, so treating them as blocking would mean the
// loop can chase moving targets forever and never converge.
func (f Findings) Blocking() int { return f.Blockers + f.Critical }

// MergeEligible is deliberately the same threshold as loop convergence:
// questions and suggestions do not block auto-merge, an unposted or
// branch-only review does.
func (f Findings) MergeEligible() bool {
	return f.PR > 0 && f.Posted && f.Blocking() == 0
}

// Summary renders the counts the way both the status output and the
// notifications phrase them. Empty categories are left out: a reader scanning
// round lines wants the one number that changed, not three zeroes around it.
func (f Findings) Summary() string {
	var parts []string
	count := func(n int, singular, plural string) {
		if n == 0 {
			return
		}
		word := plural
		if n == 1 {
			word = singular
		}
		parts = append(parts, fmt.Sprintf("%d %s", n, word))
	}
	count(f.Blockers, "blocker", "blockers")
	count(f.Critical, "critical", "critical")
	count(f.Suggestions, "suggestion", "suggestions")
	count(f.Questions, "question", "questions")
	if len(parts) == 0 {
		return "no findings"
	}
	return strings.Join(parts, ", ")
}

var (
	headingRe = regexp.MustCompile(`^##[ \t]+(.*?)[ \t]*$`)
	bulletRe  = regexp.MustCompile(`^[-*][ \t]`)
	fenceRe   = regexp.MustCompile("^```")
	// metaSigns catch an aggregator that narrated what it did instead of
	// producing the comment. Posting one of those to a PR under the user's own
	// name is worse than failing the run.
	metaSigns = regexp.MustCompile(`(?i)I tried to post|gh pr comment|exact comment I prepared`)
	// summaryHeadingStart matches the report's opening heading even when a
	// multi-turn engine glues tool narration onto the same line
	// ("…cascade.## Summary"). Case follows the rest of the section matcher.
	summaryHeadingStart = regexp.MustCompile(`(?i)##[ \t]+Summary\b`)
)

// normalizeCommentFile rewrites path so the postable report starts at its
// first ## Summary heading. Engines that emit tool chatter or a short plan
// before the five sections still yield a machine-readable comment; a file with
// no Summary heading is left alone so validateComment can reject it.
func normalizeCommentFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading the comment to normalize: %w", err)
	}
	normalized := normalizeComment(string(data))
	if normalized == string(data) {
		return nil
	}
	if err := os.WriteFile(path, []byte(normalized), 0o644); err != nil {
		return fmt.Errorf("writing the normalized comment: %w", err)
	}
	return nil
}

func normalizeAndValidateComment(path string) error {
	if err := normalizeCommentFile(path); err != nil {
		return err
	}
	return validateComment(path)
}

// normalizeComment drops everything before the first ## Summary heading so
// heading parsers that require a line-start match still see the five sections.
func normalizeComment(text string) string {
	loc := summaryHeadingStart.FindStringIndex(text)
	if loc == nil {
		return text
	}
	out := strings.TrimSpace(text[loc[0]:])
	if out == "" {
		return text
	}
	return out + "\n"
}

// validateComment checks that the aggregator produced something postable.
//
// Every rule here exists because findings.json is only trustworthy when the
// structure is exactly as specified: a renamed heading or a finding written as
// prose instead of a bullet would silently count as zero findings, and a run
// with real blockers would report itself clean.
func validateComment(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading the aggregated comment: %w", err)
	}
	text := string(data)

	lines := strings.Split(text, "\n")
	if len(lines) > 0 && fenceRe.MatchString(lines[0]) {
		return fmt.Errorf("aggregator wrapped the comment in a code fence")
	}
	if metaSigns.MatchString(text) {
		return fmt.Errorf("aggregator produced meta-output instead of a PR comment")
	}

	present := headings(text)
	for _, want := range sections {
		if !present[strings.ToLower(want)] {
			return fmt.Errorf("aggregator output is missing the '## %s' section", want)
		}
	}
	for _, want := range countedSections {
		if !sectionContentOK(text, want) {
			return fmt.Errorf("aggregator section '## %s' has neither bullet findings nor 'None.'", want)
		}
	}
	return nil
}

func countSection(text, heading string) int {
	n := 0
	forEachLineIn(text, heading, func(line string) {
		if bulletRe.MatchString(line) {
			n++
		}
	})
	return n
}

// countFindings sets the four counts from the bullets under countedSections,
// which lists the headings in the order of the fields below.
func (f *Findings) countFindings(comment string) {
	for i, n := range []*int{&f.Blockers, &f.Critical, &f.Suggestions, &f.Questions} {
		*n = countSection(comment, countedSections[i])
	}
}

// writeVerificationChanges records every finding block that differs between
// the aggregated candidate and final report. Exact matches disappear from the
// log. A rewrite therefore leaves both its old form under "Candidate" and its
// new form under "Final", without adding a second PR comment.
func writeVerificationChanges(candidatePath, verifiedPath, changesPath string) error {
	candidate, err := os.ReadFile(candidatePath)
	if err != nil {
		return fmt.Errorf("reading the aggregated candidate: %w", err)
	}
	verified, err := os.ReadFile(verifiedPath)
	if err != nil {
		return fmt.Errorf("reading the verified comment: %w", err)
	}

	var b strings.Builder
	b.WriteString("# Verification changes\n\n")
	b.WriteString("Local audit only. The final PR comment is the verified report.\n")
	changed := false
	for _, section := range countedSections {
		before, _ := sectionFindings(string(candidate), section)
		after, _ := sectionFindings(string(verified), section)
		removed, added := findingDifference(before, after)
		if len(removed) == 0 && len(added) == 0 {
			continue
		}
		changed = true
		fmt.Fprintf(&b, "\n## %s\n", section)
		writeChangedFindings(&b, "Candidate findings removed or rewritten", removed)
		writeChangedFindings(&b, "Final findings added or rewritten", added)
	}
	if !changed {
		b.WriteString("\nNo finding changes.\n")
	}
	if err := os.WriteFile(changesPath, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("writing verification changes: %w", err)
	}
	return nil
}

func findingDifference(before, after []string) (removed, added []string) {
	afterCount := make(map[string]int, len(after))
	for _, finding := range after {
		afterCount[finding]++
	}
	for _, finding := range before {
		if afterCount[finding] > 0 {
			afterCount[finding]--
			continue
		}
		removed = append(removed, finding)
	}

	beforeCount := make(map[string]int, len(before))
	for _, finding := range before {
		beforeCount[finding]++
	}
	for _, finding := range after {
		if beforeCount[finding] > 0 {
			beforeCount[finding]--
			continue
		}
		added = append(added, finding)
	}
	return removed, added
}

func writeChangedFindings(b *strings.Builder, title string, findings []string) {
	if len(findings) == 0 {
		return
	}
	fmt.Fprintf(b, "\n### %s\n\n", title)
	for _, finding := range findings {
		for _, line := range strings.Split(finding, "\n") {
			fmt.Fprintf(b, "> %s\n", line)
		}
		b.WriteByte('\n')
	}
}

// sectionFindings returns complete top-level finding blocks. A block starts at
// a bullet and includes its continuation lines through the next bullet, so the
// changelog compares the complete old and new wording. stray is non-empty prose
// before the first bullet; "None." is allowed for an empty section.
func sectionFindings(text, heading string) (out []string, stray string) {
	var current []string
	flush := func() {
		for len(current) > 1 && strings.TrimSpace(current[len(current)-1]) == "" {
			current = current[:len(current)-1]
		}
		if len(current) > 0 {
			out = append(out, strings.Join(current, "\n"))
		}
		current = nil
	}

	forEachLineIn(text, heading, func(line string) {
		if bulletRe.MatchString(line) {
			flush()
			current = []string{line}
			return
		}
		if current != nil {
			current = append(current, line)
			return
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" && !isNone(trimmed) && stray == "" {
			stray = trimmed
		}
	})
	flush()
	return out, stray
}

// sectionContentOK accepts a section that either holds bullets or says "None."
// and nothing else. A section with prose but no bullets would count as zero
// findings while actually describing some, so it fails instead.
func sectionContentOK(text, heading string) bool {
	bullets, textLines, other := 0, 0, 0
	forEachLineIn(text, heading, func(line string) {
		switch {
		case bulletRe.MatchString(line):
			bullets++
		case strings.TrimSpace(line) != "":
			textLines++
			if !isNone(line) {
				other++
			}
		}
	})
	return bullets > 0 || (textLines > 0 && other == 0)
}

var noneRe = regexp.MustCompile(`(?i)^none[.!]?([ \t]|$)`)

func isNone(line string) bool { return noneRe.MatchString(strings.TrimSpace(line)) }

func forEachLineIn(text, heading string, fn func(string)) {
	want := strings.ToLower(heading)
	inside := false
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if m := headingRe.FindStringSubmatch(line); m != nil {
			inside = strings.EqualFold(strings.TrimSpace(m[1]), want)
			continue
		}
		if inside {
			fn(line)
		}
	}
}

func headings(text string) map[string]bool {
	out := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if m := headingRe.FindStringSubmatch(sc.Text()); m != nil {
			out[strings.ToLower(strings.TrimSpace(m[1]))] = true
		}
	}
	return out
}

// Merge the two verified reports before recording changes, counting or posting.
func mergeVerifiedNotes(path, followUp string, meta promptMeta) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	author := meta.Author
	if meta.BranchOnly {
		author = ""
	}
	var findings Findings
	merged := findings.MergeNonblocking(string(data), followUp, author, meta.BaseDriftNote)
	if err := os.WriteFile(path, []byte(merged), 0o644); err != nil {
		return err
	}
	return validateComment(path)
}

// MergeNonblocking keeps the whole review authoritative for blocking findings
// while carrying over distinct Suggestions and Questions from the same head.
func (f *Findings) MergeNonblocking(whole, followUp, author, driftNote string) string {
	suggestions, questions := countSection(whole, "Suggestions"), countSection(whole, "Questions")
	whole = updateNotes(whole, followUp, "Suggestions", true)
	whole = updateNotes(whole, followUp, "Questions", true)
	f.countFindings(whole)
	if f.Suggestions != suggestions || f.Questions != questions {
		summary := "Review of the whole change: " + f.Summary() + "."
		if author != "" {
			summary = "@" + author + ", review of the whole change: " + f.Summary() + "."
		}
		if driftNote != "" {
			summary += "\n\n" + driftNote
		}
		whole = replaceSection(whole, "Summary", summary)
	}
	return whole
}

// WithoutDeliveredNotes omits notes already sent in this round from the
// next fix prompt, without changing the report or its blocking sections.
func WithoutDeliveredNotes(report, delivered string) string {
	report = updateNotes(report, delivered, "Suggestions", false)
	return updateNotes(report, delivered, "Questions", false)
}

func noteKey(item string) string {
	return strings.Join(strings.Fields(item[1:]), " ")
}

func updateNotes(whole, followUp, heading string, merge bool) string {
	extra, _ := sectionFindings(followUp, heading)
	if len(extra) == 0 {
		return whole
	}
	items, _ := sectionFindings(whole, heading)
	seen := make(map[string]bool)
	if merge {
		items = append(items, extra...)
	} else {
		for _, item := range extra {
			seen[noteKey(item)] = true
		}
	}
	var merged []string
	for _, item := range items {
		key := noteKey(item)
		if !seen[key] {
			merged = append(merged, item)
			seen[key] = true
		}
	}
	if len(merged) == 0 {
		merged = []string{"None."}
	}
	return replaceSection(whole, heading, strings.Join(merged, "\n"))
}

func replaceSection(whole, heading, body string) string {
	lines := strings.Split(whole, "\n")
	var out []string
	inside, written := false, false
	for _, line := range lines {
		if m := headingRe.FindStringSubmatch(line); m != nil {
			inside = strings.EqualFold(strings.TrimSpace(m[1]), heading)
			if inside && !written {
				out = append(out, line, "", body, "")
				written = true
			}
		}
		if !inside {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
