package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// readArguments turns what the model sent into values. It accepts the slips
// small models make when only one meaning is possible, such as "10" for 10,
// and otherwise says what is wrong and what to send instead. A repair that
// changes what was asked for is returned as a note.
func (command Command) readArguments(rawArguments json.RawMessage) (values map[string]any, notes []string, err error) {
	given, problem := decodeObject(rawArguments)

	if problem != nil {
		return nil, nil, problem
	}

	named, problem := command.matchNames(given)

	if problem != nil {
		return nil, nil, problem
	}

	values = map[string]any{}

	for _, parameter := range command.Parameters {
		raw := named[parameter.Name]

		if parameter.isLeftOut(raw) {
			if parameter.Required {
				return nil, nil, &Problem{What: parameter.Name + " is missing", Next: command.takes()}
			}

			if parameter.Default != nil {
				values[parameter.Name] = parameter.Default
			}

			continue
		}

		value, note, problem := parameter.read(raw)

		if problem != nil {
			return nil, nil, problem
		}

		if note != "" {
			notes = append(notes, note)
		}

		values[parameter.Name] = value
	}

	return values, notes, nil
}

const jsonAdvice = `Send one JSON object. Inside a text, write a line break as \n and a quote as \"`

func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, *Problem) {
	raw = bytes.TrimSpace(raw)

	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}

	// Some models send the object as a text that holds it.
	var text string

	if raw[0] == '"' && json.Unmarshal(raw, &text) == nil && strings.HasPrefix(strings.TrimSpace(text), "{") {
		raw = json.RawMessage(strings.TrimSpace(text))
	}

	var object map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	err := decoder.Decode(&object)

	var syntaxError *json.SyntaxError

	switch {
	case err == nil:
		if _, err := decoder.Token(); err != io.EOF {
			return nil, &Problem{What: "there is more after the JSON object of the arguments", Next: "Send one JSON object and nothing else"}
		}

		return object, nil

	// The usual cause is a reply that reached its length limit, and sending
	// the same again would end the same way.
	case errors.Is(err, io.ErrUnexpectedEOF):
		return nil, &Problem{
			What:     fmt.Sprintf("the arguments stop in the middle, after %d bytes, so the call was probably cut off", len(raw)),
			Next:     "Send the call again, whole. If it holds a long text, send less at a time",
			Evidence: "They end with: " + excerpt(string(raw), len(raw)),
		}

	case errors.As(err, &syntaxError):
		return nil, &Problem{
			What:     "the arguments are not valid JSON: " + syntaxError.Error(),
			Next:     jsonAdvice,
			Evidence: "The mistake is near the end of: " + excerpt(string(raw), int(syntaxError.Offset)),
		}
	}

	return nil, &Problem{What: "the arguments are not a JSON object", Next: jsonAdvice}
}

// excerpt is the text just before a place in it.
func excerpt(text string, end int) string {
	const length = 60

	end = min(max(end, 0), len(text))

	return strings.ToValidUTF8(text[max(end-length, 0):end], "")
}

// matchNames gives each argument the name of its parameter.
func (command Command) matchNames(given map[string]json.RawMessage) (map[string]json.RawMessage, *Problem) {
	names := map[string]string{}
	var candidates []string

	for _, parameter := range command.Parameters {
		candidates = append(candidates, parameter.Name)

		for _, name := range append([]string{parameter.Name}, parameter.Aliases...) {
			names[plainName(name)] = parameter.Name
		}
	}

	named := map[string]json.RawMessage{}

	// Sorted, so that the same mistake gets the same answer.
	for _, givenName := range slices.Sorted(maps.Keys(given)) {
		name, isKnown := names[plainName(givenName)]

		if !isKnown {
			return nil, &Problem{
				What: "there is no argument " + shorten(givenName),
				Next: didYouMean(givenName, candidates) + command.takes(),
			}
		}

		// Models fill in every name they know; null says nothing.
		if string(given[givenName]) == "null" {
			continue
		}

		if other, isTwice := named[name]; isTwice && !bytes.Equal(other, given[givenName]) {
			return nil, &Problem{What: name + " is given twice, with different values", Next: "Send it once, as " + name}
		}

		named[name] = given[givenName]
	}

	return named, nil
}

func (command Command) takes() string {
	if len(command.Parameters) == 0 {
		return "It takes no arguments"
	}

	var names []string

	for _, parameter := range command.Parameters {
		name := parameter.Name

		if !parameter.Required {
			name += " (optional)"
		}

		names = append(names, name)
	}

	return "The arguments are " + strings.Join(names, ", ")
}

// isLeftOut covers an empty text where one cannot be meant: for a number, a
// choice or a name.
func (parameter Parameter) isLeftOut(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}

	var text string

	return (parameter.Type != String || parameter.Kind != "" || parameter.Choices != nil) &&
		json.Unmarshal(raw, &text) == nil && strings.TrimSpace(text) == ""
}

// read returns the value: a string, int, float64 or bool, or a []any of them.
func (parameter Parameter) read(raw json.RawMessage) (value any, note string, problem *Problem) {
	items, isList := listItems(raw)

	if !parameter.List {
		// A list of one can only mean its item.
		if isList && len(items) == 1 {
			raw = items[0]
		}

		return parameter.readItem(raw)
	}

	if !isList {
		// So can one value where a list is expected, but it may also be a
		// text that holds the list.
		items = []json.RawMessage{raw}
		var text string

		if json.Unmarshal(raw, &text) == nil {
			if held, holdsList := listItems(json.RawMessage(strings.TrimSpace(text))); holdsList {
				items = held
			}
		}
	}

	values := []any{}

	for _, item := range items {
		value, _, problem := parameter.readItem(item)

		if problem != nil {
			return nil, "", problem
		}

		values = append(values, value)
	}

	if problem := parameter.checkSize(float64(len(values)), "has", "have", " items"); problem != nil {
		return nil, "", problem
	}

	return values, "", nil
}

func listItems(raw json.RawMessage) ([]json.RawMessage, bool) {
	var items []json.RawMessage

	isList := bytes.HasPrefix(raw, []byte("[")) && json.Unmarshal(raw, &items) == nil

	return items, isList
}

func (parameter Parameter) readItem(raw json.RawMessage) (value any, note string, problem *Problem) {
	var text string

	// What is not a text is read as it is written, so that 10 and "10" are
	// the same from here on.
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)

		if raw[0] == '{' || raw[0] == '[' {
			return nil, "", &Problem{What: parameter.Name + " cannot be a list or an object", Next: "Send " + parameter.expected()}
		}
	} else if string(raw) == "null" {
		return nil, "", &Problem{What: parameter.Name + " holds a null", Next: "Send " + parameter.expected()}
	}

	switch parameter.Type {
	case Boolean:
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "true":
			return true, "", nil
		case "false":
			return false, "", nil
		}

		return nil, "", parameter.wrongValue(text)

	case Integer, Number:
		number, isNumber := readNumber(text)

		if !isNumber || parameter.Type == Integer && (number != math.Trunc(number) || math.Abs(number) > 1<<53) {
			return nil, "", parameter.wrongValue(text)
		}

		if !parameter.List {
			limit, end := parameter.limitFor(number)

			switch {
			case end != "" && parameter.Clamp:
				note = fmt.Sprintf("%s was %s, but %s is the %s allowed, so that was used.", parameter.Name, formatNumber(number), formatNumber(limit), end)
				number = limit
			case end != "":
				return nil, "", parameter.checkSize(number, "is", "be", "")
			}
		}

		if parameter.Type == Integer {
			return int(number), note, nil
		}

		return number, note, nil
	}

	if parameter.Kind != "" {
		if text = cleanName(text); text == "" {
			return nil, "", &Problem{What: parameter.Name + " is empty", Next: "Send the " + parameter.Kind}
		}
	}

	if parameter.Choices != nil {
		return parameter.readChoice(text)
	}

	if !parameter.List {
		problem = parameter.checkSize(float64(utf8.RuneCountInString(text)), "has", "have", " characters")
	}

	return text, "", problem
}

func (parameter Parameter) readChoice(text string) (any, string, *Problem) {
	for _, choice := range parameter.Choices {
		if plainName(choice) == plainName(text) {
			return choice, "", nil
		}
	}

	problem := parameter.wrongValue(text)
	problem.Next = didYouMean(text, parameter.Choices) + problem.Next

	return nil, "", problem
}

func (parameter Parameter) wrongValue(text string) *Problem {
	return &Problem{What: fmt.Sprintf("%s cannot be %q", parameter.Name, shorten(text)), Next: "Send " + parameter.expected()}
}

func (parameter Parameter) expected() string {
	switch {
	case parameter.Choices != nil:
		return "one of: " + strings.Join(parameter.Choices, ", ")
	case parameter.Type == Integer:
		return "a whole number, such as 10"
	case parameter.Type == Number:
		return "a number, such as 1.5"
	case parameter.Type == Boolean:
		return "true or false"
	}

	return "a text"
}

// limitFor returns the end of the range that a size is beyond, and whether
// that is the least or the most allowed. Inside the range, end is empty.
func (parameter Parameter) limitFor(size float64) (limit float64, end string) {
	switch {
	case parameter.Minimum != nil && size < *parameter.Minimum:
		return *parameter.Minimum, "least"
	case parameter.Maximum != nil && size > *parameter.Maximum:
		return *parameter.Maximum, "most"
	}

	return size, ""
}

// checkSize checks a number, a text's length or a list's, against the range.
func (parameter Parameter) checkSize(size float64, is, must, unit string) *Problem {
	limit, end := parameter.limitFor(size)

	if end == "" {
		return nil
	}

	return &Problem{
		What: fmt.Sprintf("%s %s %s%s", parameter.Name, is, formatNumber(size), unit),
		Next: fmt.Sprintf("It must %s at %s %s%s", must, end, formatNumber(limit), unit),
	}
}

func readNumber(text string) (float64, bool) {
	number, err := strconv.ParseFloat(strings.TrimSpace(text), 64)

	return number, err == nil && !math.IsNaN(number) && !math.IsInf(number, 0)
}

func formatNumber(number float64) string { return strconv.FormatFloat(number, 'f', -1, 64) }

// cleanName frees a name of what surrounds it where a model copied it from:
// spaces, and the quotes that results and Markdown put around names. It goes
// on until nothing is left to take off, so that cleaning a call's arguments
// again, as when they are checked before and after an approval, changes
// nothing.
func cleanName(text string) string {
	text = strings.TrimSpace(text)

	if len(text) < 2 || text[0] != text[len(text)-1] || !strings.ContainsRune("\"'`", rune(text[0])) {
		return text
	}

	if text[0] == '"' {
		if unquoted, err := strconv.Unquote(text); err == nil {
			return cleanName(unquoted)
		}
	}

	inside := text[1 : len(text)-1]

	// With more of the same quote inside, as in 'a' 'b', the outer two are
	// not a pair.
	if inside == "" || strings.Contains(inside, text[:1]) {
		return text
	}

	return cleanName(inside)
}

// StandIn returns the first line, counted from 1, that stands for code the
// model left out, such as "// ... existing code ...". Written to a file, it
// would take the place of that code. isKnown tells the lines that may stay,
// as those the file already has; it may be nil.
func StandIn(text string, isKnown func(line string) bool) (number int, line string, isFound bool) {
	for index, line := range strings.Split(text, "\n") {
		if IsStandIn(line) && (isKnown == nil || !isKnown(line)) {
			return index + 1, strings.TrimSpace(line), true
		}
	}

	return 0, "", false
}

var (
	leftOutPhrases = []string{"unchanged", "as before", "omitted", "remains the same", "stays the same", "goes here"}
	codeStarts     = []string{"rest of", "the rest of", "remaining", "existing", "previous", "other", "same", "unchanged", "more"}
)

// IsStandIn tells a line that names code and says it is left out. A bare
// "..." is not one, as Python and other languages use it.
func IsStandIn(line string) bool {
	text := strings.ToLower(strings.TrimSpace(line))
	text = strings.TrimSpace(strings.Trim(text, "/#*-<>!;{}()[] \t"))

	// A stand-in is prose, which may hold an aside in brackets, as in
	// "... (existing code) ...". Code such as existing.push(...items) is not.
	if text == "" || len(text) > 100 || looksLikeCode(text) {
		return false
	}

	hasEllipsis := strings.Contains(text, "...") || strings.Contains(text, "…")
	words := strings.Trim(text, ".…()[] ")

	saysLeftOut := hasEllipsis || slices.ContainsFunc(leftOutPhrases, func(phrase string) bool { return strings.Contains(words, phrase) })

	// Whole words only: "other" must not take in "otherwise".
	namesCode := slices.ContainsFunc(codeStarts, func(start string) bool {
		rest, isStart := strings.CutPrefix(words, start)

		return isStart && (rest == "" || !isWordCharacter(rest[0]))
	})

	return saysLeftOut && namesCode
}

// looksLikeCode tells code from prose by an assignment, a bracket right
// after a name, as in push( or items[, or a spread right inside one, as in
// [...items].
func looksLikeCode(text string) bool {
	if strings.Contains(text, "=") {
		return true
	}

	for position := range len(text) {
		if !strings.ContainsRune("([{", rune(text[position])) {
			continue
		}

		if position > 0 && isWordCharacter(text[position-1]) || strings.HasPrefix(text[position+1:], "...") {
			return true
		}
	}

	return false
}

func isWordCharacter(character byte) bool {
	return character == '_' || character >= '0' && character <= '9' || character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
}

// A line number as commands show it: the number and a tab.
var lineNumberPattern = regexp.MustCompile(`^\s*\d+\t`)

// WithoutLineNumbers takes off the line numbers a model copied along with
// the lines, when every line that has text has one. It reports whether it
// did. A file of numbers and tabs looks the same, so a command should first
// try the text as it was sent.
func WithoutLineNumbers(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	isNumbered := false

	for index, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}

		number := lineNumberPattern.FindString(line)

		if number == "" {
			return text, false
		}

		lines[index] = line[len(number):]
		isNumbered = true
	}

	return strings.Join(lines, "\n"), isNumbered
}
