package tools

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	maxListedPlaces  = 5
	maxEvidenceLines = 25
	aroundLines      = 2 // shown before and after lines that are pointed at

	// The share of words a line must have in common with the quoted one to
	// be shown as the closest.
	leastAlike = 0.5

	// Characters. No code is indented this far, and as each new line gets the
	// indentation, a short text could fill the memory with it.
	maxIndentation = 1000
)

// Replacement is a text with one part of it replaced.
type Replacement struct {
	Text      string // all of it, after the change
	FirstLine int    // of the changed part in Text, counted from 1
	LastLine  int

	// Note says how the quoted text was read when it was not found as
	// written. Empty for an exact match.
	Note string
}

// Replace puts new in the place of old, which a model quoted from the text.
// Small models often quote almost right: with the line numbers they were
// shown, with spaces for tabs, or without spaces at the end. Those are tried
// too, but only a single match is ever replaced. It refuses a replacement that
// changes nothing, and new lines that would be indented by more than 1000
// characters to fit. The error is always a *Problem.
func Replace(text, old, new string) (Replacement, error) {
	if strings.TrimSpace(old) == "" {
		return Replacement{}, &Problem{What: "the text to replace is empty", Next: "Quote the lines to replace"}
	}

	noChange := &Problem{What: "the new text is the same as the old, so nothing would change", Next: "Give the text as it should become"}

	if old == new {
		return Replacement{}, noChange
	}

	type attempt struct {
		find     func(text, old, new string) (Replacement, bool, error)
		old, new string
		note     string
	}

	const (
		numbersNote = "The line numbers in the quoted text were left out"
		spacesNote  = "The quoted text matched only without regard to spaces, so the indentation of the file was kept"
	)

	attempts := []attempt{{findExact, old, new, ""}}

	// A text of numbers and tabs looks like numbered lines, so it is tried
	// as written too.
	if plain, isNumbered := WithoutLineNumbers(old); isNumbered && strings.TrimSpace(plain) != "" {
		plainNew := withoutEachLineNumber(new)
		attempts = append(attempts, attempt{findExact, plain, plainNew, numbersNote}, attempt{findLoose, plain, plainNew, numbersNote + ". " + spacesNote})
	}

	attempts = append(attempts, attempt{findLoose, old, new, spacesNote})

	for _, attempt := range attempts {
		replaced, isFound, err := attempt.find(text, attempt.old, attempt.new)

		if err != nil {
			return Replacement{}, err
		}

		// Without the line numbers or the spaces they can still be the same.
		if isFound && replaced.Text == text {
			return Replacement{}, noChange
		}

		if isFound {
			replaced.Note = attempt.note
			return replaced, nil
		}
	}

	return Replacement{}, notFound(text, old)
}

// Block shows the changed lines with their numbers and a few around them, so
// that the model need not read the file again.
func (replacement Replacement) Block() Block {
	lines := splitLines(replacement.Text)
	first := max(replacement.FirstLine-aroundLines, 1)
	last := min(replacement.LastLine+aroundLines, len(lines))

	return Block{Kind: CodeBlock, Text: strings.Join(lines[min(first-1, last):last], "\n"), FirstLine: first}
}

func replaceAt(text string, start, end int, new string) Replacement {
	first := strings.Count(text[:start], "\n") + 1

	return Replacement{
		Text:      text[:start] + new + text[end:],
		FirstLine: first,
		LastLine:  first + strings.Count(strings.TrimSuffix(new, "\n"), "\n"),
	}
}

func findExact(text, old, new string) (Replacement, bool, error) {
	var lines []int

	first, from, line := 0, 0, 1

	// From just after each match, as matches can overlap: "}\n}" is twice in
	// "}\n}\n}".
	for {
		next := strings.Index(text[from:], old)

		if next < 0 {
			break
		}

		if len(lines) == 0 {
			first = next
		}

		line += strings.Count(text[from:from+next+1], "\n")
		from += next + 1

		// A text that starts with a line break is on the line before it.
		lines = append(lines, line-strings.Count(old[:1], "\n"))
	}

	if len(lines) != 1 {
		return Replacement{}, false, tooMany(lines)
	}

	start, end := first, first+len(old)
	before, _, isLines := strings.Cut(text, "\n")
	isPartOfLine := isLines && strings.HasSuffix(before, "\r") && !strings.Contains(old, "\n")

	// A quote that starts with a line break takes all of it, not only the \n.
	startsInBreak := old[0] == '\n' && strings.HasSuffix(text[:first], "\r")

	if startsInBreak {
		start--
	}

	// Lines put in the place of a part of one get the endings of the others.
	if isPartOfLine || startsInBreak {
		new = strings.ReplaceAll(withoutReturns(new), "\n", "\r\n")
	}

	return replaceAt(text, start, end, new), true, nil
}

// findLoose compares whole lines without the spaces around them. The new
// text gets the indentation and the line endings of the lines it replaces.
func findLoose(text, old, new string) (Replacement, bool, error) {
	oldLines, blankBefore, blankAfter := withoutBlankEnds(strings.Split(withoutReturns(old), "\n"))
	textLines := strings.Split(text, "\n")
	trimmedText, trimmedOld := trimEach(textLines), trimEach(oldLines)

	var lines []int

	for start := 0; start+len(oldLines) <= len(textLines); start++ {
		if slices.Equal(trimmedText[start:start+len(oldLines)], trimmedOld) {
			lines = append(lines, start+1)
		}
	}

	if len(lines) != 1 {
		return Replacement{}, false, tooMany(lines)
	}

	replaced := textLines[lines[0]-1:][:len(oldLines)]
	start := 0

	for _, line := range textLines[:lines[0]-1] {
		start += len(line) + 1
	}

	end := start + len(strings.Join(replaced, "\n"))

	// Without the lines, their last line break would leave an empty one.
	if new == "" {
		return replaceAt(text, start, min(end+1, len(text)), ""), true, nil
	}

	newLines := strings.Split(strings.TrimSuffix(withoutReturns(new), "\n"), "\n")

	// The blank lines around old were not matched, so they must not be added
	// with new. The line break at its end is already off.
	for ; blankBefore > 0 && len(newLines) > 1 && strings.TrimSpace(newLines[0]) == ""; blankBefore-- {
		newLines = newLines[1:]
	}

	for ; blankAfter > 1 && len(newLines) > 1 && strings.TrimSpace(newLines[len(newLines)-1]) == ""; blankAfter-- {
		newLines = newLines[:len(newLines)-1]
	}

	if err := indent(newLines, oldLines, replaced, text, lines[0]); err != nil {
		return Replacement{}, false, err
	}

	ending := "\n"

	if strings.HasSuffix(replaced[0], "\r") {
		ending = "\r\n"
	}

	new = strings.Join(newLines, ending)

	// The last line of a text may have no ending.
	if strings.HasSuffix(replaced[len(replaced)-1], "\r") {
		new += "\r"
	}

	return replaceAt(text, start, end, new), true, nil
}

// indent gives the new lines the indentation of the text, going by how the
// old lines were quoted and how the text has them.
func indent(newLines, oldLines, replaced []string, text string, first int) error {
	known := map[string]string{} // as quoted, and as the text has it
	baseQuoted, baseActual := indentOf(oldLines[0]), indentOf(replaced[0])
	usesTabs, isUnclear, ratio := false, false, 0.0

	for index, line := range oldLines {
		if strings.TrimSpace(line) == "" {
			continue
		}

		quoted, actual := indentOf(line), indentOf(replaced[index])
		before, isKnown := known[quoted]
		isUnclear = isUnclear || isKnown && before != actual
		known[quoted] = actual
		usesTabs = usesTabs || strings.Contains(actual, "\t")

		if change := len(quoted) - len(baseQuoted); change != 0 && ratio <= 0 {
			ratio = float64(len(actual)-len(baseActual)) / float64(change)
		}
	}

	problem := &Problem{
		What:     "the quoted text is there only with other indentation, which does not tell how to indent the new lines",
		Next:     "Quote the lines and write the new ones with the indentation they have below",
		Evidence: withNumbers(replaced, first),
	}

	if isUnclear {
		if len(newLines) != len(oldLines) {
			return problem
		}

		for index, line := range newLines {
			newLines[index] = strings.TrimRight(indentOf(replaced[index])+strings.TrimSpace(line), " \t")
		}

		return nil
	}

	if baseActual == "" && !usesTabs {
		usesTabs = strings.Contains(text, "\n\t")
	}

	for index, line := range newLines {
		quoted := indentOf(line)
		actual, isKnown := known[quoted]

		if strings.TrimSpace(line) == "" {
			continue
		}

		length := float64(len(actual))

		// Deeper or less deep than all that was quoted: as many steps from
		// the first line as the model wrote.
		if !isKnown {
			step := ratio

			switch isTabs := strings.Contains(quoted, "\t"); {
			case step > 0 || isTabs == usesTabs:
				step = cmp.Or(max(step, 0), 1)
			case isTabs:
				step = 4
			case len(baseActual) > 0 && len(baseQuoted) > len(baseActual):
				step = float64(len(baseActual)) / float64(len(baseQuoted))
			default:
				step = 0.25
			}

			length = max(math.Round(float64(len(baseActual))+step*float64(len(quoted)-len(baseQuoted))), 0)
		}

		if length > maxIndentation {
			return problem
		}

		if !isKnown {
			character := " "

			if usesTabs {
				character = "\t"
			}

			actual = strings.Repeat(character, int(length))
		}

		newLines[index] = actual + line[len(quoted):]
	}

	return nil
}

// tooMany is the error for more than one match, and none for no match.
func tooMany(lines []int) error {
	if len(lines) == 0 {
		return nil
	}

	where := strings.Trim(strings.ReplaceAll(fmt.Sprint(lines[:min(len(lines), maxListedPlaces)]), " ", ", "), "[]")

	if len(lines) > maxListedPlaces {
		where += " and more"
	}

	return &Problem{What: fmt.Sprintf("the text to replace is there %d times, at line %s", len(lines), where), Next: "Quote more of the lines around the one you mean, so that only it matches"}
}

// notFound shows the lines most like the first quoted one, to copy from.
func notFound(text, old string) error {
	problem := &Problem{What: "the text to replace is not there", Next: "Copy it exactly as it is, without line numbers"}
	plainOld, _ := WithoutLineNumbers(old)
	oldLines, _, _ := withoutBlankEnds(strings.Split(plainOld, "\n"))
	wanted := wordsOf(oldLines[0])
	lines := splitLines(text)
	best, most := 0, 0.0

	for index, line := range lines {
		if alike := likeness(wanted, wordsOf(line)); alike > most {
			best, most = index, alike
		}
	}

	if most < leastAlike {
		return problem
	}

	first, last := max(best-aroundLines, 0), min(best+len(oldLines)+aroundLines, len(lines))

	problem.Next += ". The closest lines are below"
	problem.Evidence = withNumbers(lines[first:last], first+1)

	return problem
}

// withNumbers writes lines as commands show them, up to a number of them.
func withNumbers(lines []string, first int) string {
	var written []string

	for index, line := range lines[:min(len(lines), maxEvidenceLines)] {
		written = append(written, fmt.Sprintf("%d\t%s", first+index, Cut(strings.TrimSuffix(line, "\r"), 300)))
	}

	return strings.Join(written, "\n")
}

// likeness is the share of their words two lines have in common.
func likeness(first, second map[string]bool) float64 {
	shared := 0

	for word := range first {
		if second[word] {
			shared++
		}
	}

	return float64(shared) / float64(max(len(first)+len(second)-shared, 1))
}

func wordsOf(line string) map[string]bool {
	words := map[string]bool{}

	for word := range strings.FieldsFuncSeq(line, func(character rune) bool {
		return character != '_' && !unicode.IsLetter(character) && !unicode.IsDigit(character)
	}) {
		words[word] = true
	}

	return words
}

var lineNumber = regexp.MustCompile(`(?m)^[ ]*\d+\t`)

// withoutEachLineNumber takes them off the lines that have one, as a model
// adds lines without a number to those it copied.
func withoutEachLineNumber(text string) string { return lineNumber.ReplaceAllString(text, "") }

func withoutReturns(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

func trimEach(lines []string) []string {
	trimmed := make([]string, len(lines))

	for index, line := range lines {
		trimmed[index] = strings.TrimSpace(line)
	}

	return trimmed
}

func withoutBlankEnds(lines []string) (kept []string, before, after int) {
	isText := func(line string) bool { return strings.TrimSpace(line) != "" }
	before = max(slices.IndexFunc(lines, isText), 0)
	end := len(lines)

	for end > before+1 && !isText(lines[end-1]) {
		end--
	}

	return lines[before:end], before, len(lines) - end
}

func indentOf(line string) string { return line[:len(line)-len(strings.TrimLeft(line, " \t"))] }
