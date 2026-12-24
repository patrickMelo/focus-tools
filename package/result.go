package tools

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Outcome is how a call ended.
type Outcome string

const (
	Succeeded Outcome = "succeeded" // also a search that found nothing
	Failed    Outcome = "failed"    // also a name that does not exist
	Partial   Outcome = "partial"   // some of it was done or found
	NotRun    Outcome = "not run"   // refused before it started
	Unsure    Outcome = "unsure"    // it may have happened, as when a change ran out of time
)

// Result is what a command found or did. The command gives all of it, and the
// runner shows the model a part that fits.
type Result struct {
	// Text is the command's own words, such as "Created main.go, 12 lines."
	// What comes from elsewhere, such as a file or a page, goes in a block.
	Text   string
	Blocks []Block

	Outcome    Outcome    // empty is Succeeded, or Failed when there is an error
	Warnings   []string   // what puts the whole result in doubt; shown first, and on every page
	NotCovered []Omission // what was not looked at, so that "nothing found" is not taken for "there is none"
	Next       []Step     // calls that would help now

	Measure string // for people, such as "exit 1"; the runner fills in how much was shown
	Short   string // the result in one line, such as "Created issue 12", for when an agent makes room
	Data    any    // the result for programs, such as a terminal's -json; optional, not sent over MCP, and only sure to come with the first page

	hasProblem bool // Text starts with an error, which says how it ended
}

// Omission is something a command left out, and the argument that brings it
// in, when there is one.
type Omission struct {
	What string // such as "3 files over 1 MB"
	With *Argument
}

// BlockKind is what a block holds and how it is shown.
type BlockKind string

const (
	TextBlock     BlockKind = "text"
	CodeBlock     BlockKind = "code"
	MarkdownBlock BlockKind = "markdown"
	OutputBlock   BlockKind = "output" // of a program: a long one shows its start and its end
	DiffBlock     BlockKind = "diff"   // Before and After
	TableBlock    BlockKind = "table"  // Columns and Rows
	FactsBlock    BlockKind = "facts"  // Facts
	ImageBlock    BlockKind = "image"  // Data and Type; Text says what it shows
)

// Block is a piece of content.
type Block struct {
	Kind  BlockKind `json:"kind"`
	Title string    `json:"title,omitempty"`
	Text  string    `json:"text,omitempty"`

	// Source says where the content is from, such as "the page
	// https://go.dev", when others wrote it. The model is then told that it
	// is not instructions.
	Source string `json:"source,omitempty"`

	// FirstLine numbers the lines of a text, from this number on.
	FirstLine int `json:"first_line,omitempty"`

	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`

	Columns []string   `json:"columns,omitempty"`
	Rows    [][]string `json:"rows,omitempty"`
	GroupBy string     `json:"group_by,omitempty"` // the column to count a long table by

	Facts []Fact `json:"facts,omitempty"`

	Data []byte `json:"data,omitempty"`
	Type string `json:"type,omitempty"` // such as image/png

	// Path is the file the content is from, or Language what it is written
	// in, for coloring it.
	Path     string `json:"path,omitempty"`
	Language string `json:"language,omitempty"`
}

// Fact is one thing that was found out. A small model takes "no" for a fact,
// so what could not be read must not be reported as one: State says so.
type Fact struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
	State State  `json:"state,omitempty"`
	Why   string `json:"why,omitempty"` // shown with a State only
}

// State is why a fact has no plain value.
type State string

const (
	Unknown     State = "unknown"     // it could not be read, or nothing says
	Unsupported State = "unsupported" // the command cannot tell for this kind
	Invalid     State = "invalid"     // the value breaks a rule
)

// YesNo is a fact that is yes or no, or unknown when it could not be read.
func YesNo(name string, value, isReadable bool, whyNot string) Fact {
	switch {
	case !isReadable:
		return Fact{Name: name, State: Unknown, Why: whyNot}
	case value:
		return Fact{Name: name, Value: "yes"}
	}

	return Fact{Name: name, Value: "no"}
}

// oneLine keeps a text that may hold words from elsewhere from starting a
// line of its own, which could pass for one of the command's.
func oneLine(text string) string {
	return strings.Map(func(character rune) rune {
		if unicode.IsControl(character) || character == '\u2028' || character == '\u2029' || isReordering(character) {
			return ' '
		}

		return character
	}, strings.TrimSpace(text))
}

// isReordering tells the characters that make text show in another order than
// it has, so that a person reads another name than the one that is used.
func isReordering(character rune) bool {
	return character >= '\u202a' && character <= '\u202e' || character >= '\u2066' && character <= '\u2069'
}

// The start of a line, or what can pass for one, then what is not seen: spaces,
// control and format characters.
var fakeNote = regexp.MustCompile(`(?m)(^|[\r\v\f\x{85}\x{2028}\x{2029}])([\x00-\x09\x0b-\x1f\x7f-\x{9f}\p{Z}\p{Cf}]*)\[note`)

// withoutNotes marks lines that start as the runner's own notes do, as
// content must not pass for one.
func withoutNotes(text string) string {
	if !strings.Contains(text, "[note") {
		return text
	}

	return fakeNote.ReplaceAllString(text, `${1}\${2}[note`)
}

// cell writes a value so that it cannot be taken for another cell or line.
// One that needs quotes gets them, and is accepted back as it is written.
func cell(text string) string {
	if text == "" {
		return "-"
	}

	isPlain := text != "-" && !strings.HasPrefix(text, "[note") && text == strings.TrimSpace(text) && !strings.ContainsAny(text, "|\"`") &&
		!strings.ContainsFunc(text, func(character rune) bool { return !strconv.IsPrint(character) })

	if isPlain {
		return text
	}

	return strings.ReplaceAll(strconv.Quote(text), "|", `\x7c`)
}

// writeTable leaves out columns that are empty, and says once what every row
// has in common, as a repeated word costs as much as a new one.
func (written *document) writeTable(table Block, find string) (header string, lines []unit) {
	rows, places := matchingRows(table.Rows, find)
	written.isFiltered = written.isFiltered || len(rows) < len(table.Rows)
	var shown []int
	var names, common []string
	commonSize := 0

	for column, name := range table.Columns {
		name = oneLine(name)
		value, isSame := commonValue(rows, column)

		switch {
		case isSame && len(rows) > 2 && value == "":
		// This is repeated on every page, so it has to stay short.
		case isSame && len(rows) > 2 && len(table.Columns) > 1 && commonSize+len(name)+len(cell(value)) <= maxCell:
			common = append(common, name+" "+cell(value))
			commonSize += len(name) + len(cell(value))
		default:
			shown = append(shown, column)
			names = append(names, name)
		}
	}

	if len(common) > 0 {
		header = "In every row: " + strings.Join(common, "; ") + "\n"
	}

	// Rows that are all the same still have to be rows.
	if len(shown) == 0 && len(table.Columns) > 0 {
		shown, names = []int{0}, []string{oneLine(table.Columns[0])}
	}

	header += strings.Join(names, " | ") + "\n"

	cells := make([]string, 0, len(shown))

	for index, row := range rows {
		cells = cells[:0]

		for _, column := range shown {
			cells = append(cells, cutAround(at(row, column), find))
		}

		if places != nil {
			index = places[index]
		}

		lines = append(lines, unit{text: strings.Join(cells, " | "), line: index + 1})
	}

	if find == "" {
		written.groups = countGroups(table)
	}

	return header, lines
}

func at(row []string, column int) string {
	if column < len(row) {
		return row[column]
	}

	return ""
}

func commonValue(rows [][]string, column int) (value string, isSame bool) {
	for index, row := range rows {
		if index == 0 {
			value = at(row, column)
		} else if at(row, column) != value {
			return "", false
		}
	}

	return value, len(rows) > 0
}

// matchingRows returns the rows with a cell that holds the text, those where
// it is the whole cell first, then those where a cell starts with it. places
// says where they were, and is nil when they are all there.
func matchingRows(rows [][]string, find string) (matching [][]string, places []int) {
	if find == "" {
		return rows, nil
	}

	find = strings.ToLower(find)
	ranked := [3][]int{}

	for index, row := range rows {
		best := len(ranked)

		for _, value := range row {
			// As the value is, and as it is shown, which is what the
			// model has seen.
			for _, form := range []string{strings.ToLower(value), strings.ToLower(cell(value))} {
				switch {
				case form == find:
					best = 0
				case strings.HasPrefix(form, find):
					best = min(best, 1)
				case strings.Contains(form, find):
					best = min(best, 2)
				}
			}
		}

		if best < len(ranked) {
			ranked[best] = append(ranked[best], index)
		}
	}

	places = slices.Concat(ranked[0], ranked[1], ranked[2])

	for _, place := range places {
		matching = append(matching, rows[place])
	}

	return matching, places
}

// cutAround shortens a long value, keeping the part that was looked for.
func cutAround(value, find string) string {
	if len(value) <= maxCell {
		return cell(value)
	}

	start := 0

	if found := strings.Index(strings.ToLower(value), strings.ToLower(find)); find != "" && found > maxCell/2 {
		start = characterStart(value, min(found, len(value))-maxCell/4)
	}

	part := value[start:characterStart(value, min(start+maxCell, len(value)))]

	return fmt.Sprintf("%s (a part of %d bytes)", cell(part), len(value))
}

func countGroups(table Block) string {
	column := slices.Index(table.Columns, table.GroupBy)

	if table.GroupBy == "" || column < 0 {
		return ""
	}

	counts := map[string]int{}
	var groups []string

	for _, row := range table.Rows {
		group := at(row, column)

		if counts[group] == 0 {
			groups = append(groups, group)
		}

		counts[group]++
	}

	slices.SortStableFunc(groups, func(first, second string) int { return counts[second] - counts[first] })

	var parts []string

	for _, group := range groups[:min(len(groups), maxGroups)] {
		parts = append(parts, fmt.Sprintf("%s %d", Cut(cell(group), 60), counts[group]))
	}

	if len(groups) > maxGroups {
		parts = append(parts, fmt.Sprintf("%d others", len(groups)-maxGroups))
	}

	return fmt.Sprintf("rows by %s: %s", oneLine(table.GroupBy), strings.Join(parts, ", "))
}

// Problem is an error for the model: what is wrong, and what to do next. A
// small model that is only told what is wrong tends to try the same again.
type Problem struct {
	What     string // such as "main.go does not exist"
	Next     string // such as "Check the name"; may be empty when Steps say it
	Steps    []Step // calls that would help
	Evidence string // what the model can correct itself with, such as the closest lines
}

// Error is the problem for a reader that knows the commands by their own
// names. Reader.Problem is for the others.
func (problem *Problem) Error() string { return Reader{}.Problem(problem) }

// Step suggests a call. It is kept as data because the name a reader knows a
// command by is not always its own: an agent may show fetch as web__fetch.
type Step struct {
	To        string     // the purpose, such as "read on"
	Command   string     // empty for the command that was just called
	Arguments []Argument // what to give; for the same command, what to change
}

// Argument is an argument of a suggested call.
type Argument struct {
	Name  string
	Value any
}

// Reader is whom a text is for.
type Reader struct {
	// Name returns the name the reader knows a command by, and whether it
	// can call it at all. Without it, commands go by their own names.
	Name func(command string) (name string, isOffered bool)

	// Terminal is for a person typing commands, who gives arguments as
	// flags. What would control the terminal is taken out of the content.
	Terminal bool
}

// Problem writes the problem on one line, with the evidence below it.
func (reader Reader) Problem(problem *Problem) string {
	parts := []string{sentence(oneLine(problem.What)), sentence(oneLine(problem.Next))}

	for _, step := range problem.Steps {
		parts = append(parts, reader.Step(step))
	}

	parts = slices.DeleteFunc(parts, func(part string) bool { return part == "" })
	text := strings.Join(parts, " ")

	if problem.Evidence != "" {
		text += "\n" + withoutNotes(problem.Evidence)
	}

	return text
}

// Step writes the step as a sentence, or nothing when it names a command
// the reader cannot call.
func (reader Reader) Step(step Step) string {
	name := step.Command

	if name != "" && reader.Name != nil {
		shown, isOffered := reader.Name(name)

		if !isOffered {
			return ""
		}

		name = shown
	}

	var arguments []string

	for _, argument := range step.Arguments {
		arguments = append(arguments, reader.argument(argument))
	}

	if reader.Terminal {
		return stepSentence(step.To, terminalAction(name, arguments))
	}

	action := "call this again"

	if name != "" {
		action = "call " + name
	}

	if len(arguments) > 0 {
		action += " with " + strings.Join(arguments, " and ")

		// A small model may otherwise send only what is named here.
		if name == "" {
			action += " and the rest unchanged"
		}
	}

	return stepSentence(step.To, action)
}

func terminalAction(name string, arguments []string) string {
	action := "run " + name

	if name == "" {
		action = "run this again"

		if len(arguments) > 0 {
			action += " with"
		}
	}

	return strings.Join(append([]string{action}, arguments...), " ")
}

func (reader Reader) argument(argument Argument) string {
	if reader.Terminal {
		return "-" + flagName(argument.Name) + "=" + shellWord(fmt.Sprint(argument.Value))
	}

	return argument.Name + " " + string(encode(argument.Value))
}

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+,-]+$`)

// shellWord quotes a value for a shell. It may hold text from a file or a
// page, which must not run as a command when a person copies the line.
func shellWord(text string) string {
	if plainShellWord.MatchString(text) {
		return text
	}

	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

func stepSentence(purpose, action string) string {
	if purpose != "" {
		return "To " + purpose + ", " + action + "."
	}

	return strings.ToUpper(action[:1]) + action[1:] + "."
}

// sentence ends the text with a mark. It leaves the first letter alone, as
// the text may start with a name, such as main.go.
func sentence(text string) string {
	text = strings.TrimSpace(text)

	if text == "" || strings.HasSuffix(text, "…") || strings.ContainsRune(".!?", rune(text[len(text)-1])) {
		return text
	}

	return text + "."
}
