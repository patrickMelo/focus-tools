// Package tools is for building tools that small local models use well. A
// command is written once, as a function that takes a struct, and then runs
// over MCP, in a terminal, or inside an agent:
//
//	func main() {
//		runner := &tools.Runner{Commands: tools.NewSet(read)}
//		os.Exit(tools.Main(tools.App{Name: "files", Runner: runner}))
//	}
//
// "files read main.go" runs a command, "files help read" explains it, and
// "files mcp" starts the MCP server.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Effect is what a command does to the world. Whoever runs it decides from
// this whether to ask the user first.
type Effect string

const (
	Reads    Effect = "reads"    // changes nothing
	Changes  Effect = "changes"  // adds or changes something
	Destroys Effect = "destroys" // may remove what cannot be brought back
)

// Definition is what New makes a command from. Name, Description, Effect
// and Run are required.
type Definition[Arguments any] struct {
	Name        string // lower case, such as fetch or open_for_person
	Title       string // for people; optional
	Description string // for the model, which reads it with every request: keep it short
	Effect      Effect
	Local       bool     // reaches nothing outside this machine
	Aliases     []string // other names a model may use for it, such as cat for read

	Timeout time.Duration // how long a call may take; 0 leaves it to the runner
	Polls   bool          // the same call is expected again and again, as to wait for something

	// Confirms means that Run calls Confirm before it destroys anything. A
	// terminal asks before all other commands that destroy.
	Confirms bool

	// Describe says what a call will do, for people, before it runs. What
	// it leaves empty is filled in from the arguments. It must do nothing
	// but describe, as the user may still refuse the call.
	Describe func(arguments Arguments) Description

	// Subjects says what a call acts on, when the subject tags cannot, as
	// for a shell command made of several.
	Subjects func(arguments Arguments) Subjects

	// Check refuses a call before it runs, with an error as Run gives. It
	// must change nothing.
	Check func(ctx context.Context, arguments Arguments) error

	// Run does the work. An error should be a Problem, which says what to
	// do next. When the context ends, it returns what it has together with
	// the context's error, so that the model learns that it is not all.
	Run func(ctx context.Context, arguments Arguments) (Result, error)
}

// Command is one command. Make it with New.
type Command struct {
	Name        string
	Title       string
	Description string
	Effect      Effect
	Local       bool
	Aliases     []string
	Parameters  []Parameter
	Timeout     time.Duration
	Polls       bool
	Confirms    bool
	IsPaged     bool // its arguments embed Paging

	// HasOwnSubjects means that the code works out what a call acts on, and
	// the subject tags do not tell.
	HasOwnSubjects bool

	// prepare fills in what depends on the type of the arguments.
	prepare func(call *Call, values map[string]any)
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// New makes a command whose arguments are the fields of a struct:
//
//	type readArguments struct {
//		Path   string `json:"path" kind:"path" subject:"true" alias:"file" help:"For example: source/main.go"`
//		Offset int    `json:"offset,omitempty" min:"1" help:"First line to show"`
//	}
//
// A field is a string, an int, a float64, a bool, or a list of one of the
// first three. Its tags are:
//
//   - json: the argument's name; with omitempty it may be left out
//   - help: what it is, for the model and the terminal
//   - alias: other names a model may use for it, separated by commas
//   - default: its value when left out, which also makes it optional
//   - choices: the only values allowed, separated by commas
//   - min, max: the range of a number, the length of a text in characters, or
//     the number of items in a list
//   - clamp: "true" brings a number outside its range to the nearest end, and
//     tells the model, where it would be refused otherwise
//   - kind: what a text names, such as path, url or symbol. It is then freed
//     of the quotes and spaces a model copies along with a name
//   - subject: "true" when it is what the call acts on, for approval rules
//   - position: its place on the command line, from 1; others are flags
//
// Structs may be embedded, to share arguments between commands. One of them
// is Paging, for a command whose results can be long.
//
// New panics when the definition is wrong: that is a mistake in the program,
// which its first start or test should show.
func New[Arguments any](definition Definition[Arguments]) Command {
	parameters, err := readParameters(reflect.TypeFor[Arguments]())

	isPaged := slices.ContainsFunc(parameters, func(parameter Parameter) bool { return parameter.isPaging })

	if err == nil {
		err = checkDefinition(definition)
	}

	if err == nil && isPaged && definition.Effect != Reads {
		err = errors.New("only a command that reads can embed Paging, as reading on calls it again")
	}

	if err != nil {
		panic(fmt.Sprintf("command %q: %v", definition.Name, err))
	}

	return Command{
		Name:        definition.Name,
		Title:       definition.Title,
		Description: definition.Description,
		Effect:      definition.Effect,
		Local:       definition.Local,
		Aliases:     definition.Aliases,
		Parameters:  parameters,
		Timeout:     definition.Timeout,
		Polls:       definition.Polls,
		Confirms:    definition.Confirms,
		IsPaged:     isPaged,

		HasOwnSubjects: definition.Subjects != nil,

		prepare: func(call *Call, values map[string]any) {
			var arguments Arguments
			setFields(reflect.ValueOf(&arguments).Elem(), parameters, values)

			if definition.Subjects != nil {
				call.Subjects = definition.Subjects(arguments)
			} else {
				call.Subjects = taggedSubjects(parameters, values)
			}

			if definition.Describe != nil {
				call.Description = definition.Describe(arguments)
			}

			call.Description.fillIn(parameters, values)

			call.check = func(ctx context.Context) error {
				if definition.Check == nil {
					return nil
				}

				return definition.Check(ctx, arguments)
			}

			call.run = func(ctx context.Context) (Result, error) { return definition.Run(ctx, arguments) }
		},
	}
}

func checkDefinition[Arguments any](definition Definition[Arguments]) error {
	for _, name := range append([]string{definition.Name}, definition.Aliases...) {
		if !namePattern.MatchString(name) {
			return fmt.Errorf("%q cannot be a name", name)
		}
	}

	switch {
	case definition.Description == "":
		return errors.New("there is no description")
	case definition.Effect != Reads && definition.Effect != Changes && definition.Effect != Destroys:
		return errors.New("the effect must be Reads, Changes or Destroys")
	case definition.Run == nil:
		return errors.New("there is no Run")
	}

	return nil
}

// Prepare checks and repairs the arguments, a JSON object, without running
// anything. The error is always a *Problem.
func (command Command) Prepare(rawArguments json.RawMessage) (Call, error) {
	values, notes, err := command.readArguments(rawArguments)

	if err != nil {
		return Call{}, err
	}

	call := Call{Command: command, Arguments: encodeValues(command.Parameters, values), Notes: notes}

	if command.IsPaged {
		call.paging.Offset, _ = values["offset"].(int)
		call.paging.Find, _ = values["find"].(string)

		content := slices.DeleteFunc(slices.Clone(command.Parameters), func(parameter Parameter) bool { return parameter.isPaging })
		call.content = command.Name + " " + string(encodeValues(content, values))
	}

	command.prepare(&call, values)

	return call, nil
}

// Set is the commands of one program, in the order the model sees them.
type Set struct {
	commands []Command
}

// NewSet panics when two commands could be taken for each other, as names
// are matched without regard to case and separators.
func NewSet(commands ...Command) Set {
	owners := map[string]string{}

	for _, added := range commands {
		if err := claimNames(owners, added.Name, added.Aliases); err != nil {
			panic(fmt.Sprintf("command %q: %v", added.Name, err))
		}
	}

	return Set{commands: commands}
}

// All returns the commands in order.
func (set Set) All() []Command { return set.commands }

// Find returns the command that goes by a name or an alias. The error is
// always a *Problem, which says what was probably meant.
func (set Set) Find(name string) (Command, error) {
	var names []string

	for _, candidate := range set.commands {
		names = append(names, candidate.Name)

		for _, known := range append([]string{candidate.Name}, candidate.Aliases...) {
			if plainName(known) == plainName(name) {
				return candidate, nil
			}
		}
	}

	return Command{}, &Problem{
		What: "there is no command " + shorten(name),
		Next: didYouMean(name, names) + "The commands are " + strings.Join(names, ", "),
	}
}

// Prepare finds the command and checks the arguments, without running it.
// The error is always a *Problem.
func (set Set) Prepare(name string, rawArguments json.RawMessage) (Call, error) {
	found, err := set.Find(name)

	if err != nil {
		return Call{}, err
	}

	return found.Prepare(rawArguments)
}

// Cost is what offering a command takes from the model's context in every
// request.
type Cost struct {
	Name   string
	Bytes  int
	Tokens int // estimated: how text becomes tokens differs between models
}

// About four bytes of English or JSON make a token.
const bytesPerToken = 4

// Costs returns what each command costs, in order.
func (set Set) Costs() []Cost {
	var costs []Cost

	for _, listed := range set.commands {
		// What a client gives the model of a command, give or take what its
		// chat template adds.
		var definition objectWriter
		definition.add("name", listed.Name)
		definition.add("description", listed.Description)
		definition.add("parameters", listed.Schema())

		size := len(definition.object())
		costs = append(costs, Cost{Name: listed.Name, Bytes: size, Tokens: (size + bytesPerToken - 1) / bytesPerToken})
	}

	return costs
}

// Where Advice starts to complain. These are judgment, not measurements.
const (
	manyCommands        = 10
	manyParameters      = 6
	longDescription     = 400 // bytes
	longParameterHelp   = 160
	expensiveDefinition = 500 // tokens
)

// Advice names what is likely to be too much for a small model, or too
// little. It is for the author of the commands, and none of it is an error.
func (set Set) Advice() []string {
	var advice []string

	if len(set.commands) > manyCommands {
		advice = append(advice, fmt.Sprintf("%d commands: a small model chooses worse from a long list.", len(set.commands)))
	}

	for index, cost := range set.Costs() {
		listed := set.commands[index]
		add := func(format string, values ...any) {
			advice = append(advice, listed.Name+": "+fmt.Sprintf(format, values...))
		}

		if cost.Tokens > expensiveDefinition {
			add("about %d tokens in every request.", cost.Tokens)
		}

		if len(listed.Description) > longDescription {
			add("the description has %d bytes; %d or less is better.", len(listed.Description), longDescription)
		}

		if len(listed.Parameters) > manyParameters {
			add("%d arguments; %d or less is better.", len(listed.Parameters), manyParameters)
		}

		for _, parameter := range listed.Parameters {
			switch {
			case parameter.Help == "" && parameter.Choices == nil:
				add("%s has no help.", parameter.Name)
			case len(parameter.Help) > longParameterHelp:
				add("the help of %s has %d bytes; %d or less is better.", parameter.Name, len(parameter.Help), longParameterHelp)
			}
		}
	}

	return advice
}

// Call is one call of a command, checked and ready to run. What it says it
// will do and what it does come from the same arguments, so a user who
// approves one has approved the other.
type Call struct {
	Command     Command
	Arguments   json.RawMessage // as they are used: repaired, in order, with defaults
	Notes       []string        // repairs that change what was asked, for the model
	Description Description
	Subjects    Subjects

	paging  Paging
	content string // of a paged command: the call without paging, which is what the result is of

	check func(ctx context.Context) error
	run   func(ctx context.Context) (Result, error)
}

// Key is the same for two calls that ask for the same thing, however their
// arguments were written.
func (call Call) Key() string { return call.Command.Name + " " + string(call.Arguments) }

// Check runs the command's own checks.
func (call Call) Check(ctx context.Context) error { return call.check(ctx) }

// Run runs the command. It does not run its checks.
func (call Call) Run(ctx context.Context) (Result, error) { return call.run(ctx) }

// Description tells people what a call will do.
type Description struct {
	Summary string  `json:"summary"`           // on one line, such as the path or the command
	Measure string  `json:"measure,omitempty"` // how much, such as "+3 −1"
	Preview []Block `json:"preview,omitempty"` // the rest, such as the change to a file
}

// Subject is one thing a call acts on.
type Subject struct {
	Kind  string // the argument's kind, such as path; may be empty
	Value string
}

// Subjects are all the things a call acts on, which an approval rule must
// match every one of. Unknown means they cannot be told, and the user should
// be asked. Neither means the command has none to name.
type Subjects struct {
	List    []Subject
	Unknown bool
}

func taggedSubjects(parameters []Parameter, values map[string]any) Subjects {
	var subjects Subjects

	for _, parameter := range parameters {
		if !parameter.Subject {
			continue
		}

		value, isGiven := values[parameter.Name]
		items, isList := value.([]any)

		if isGiven && !isList {
			items = []any{value}
		}

		// Left out, it stands for something only the command knows.
		if len(items) == 0 {
			return Subjects{Unknown: true}
		}

		for _, item := range items {
			subjects.List = append(subjects.List, Subject{Kind: parameter.Kind, Value: fmt.Sprint(item)})
		}
	}

	return subjects
}

// Texts longer than this get a block of their own.
const maxSummaryText = 80

// fillIn describes a call by its arguments, where the command did not.
func (description *Description) fillIn(parameters []Parameter, values map[string]any) {
	if description.Summary == "" {
		description.Summary = summarize(parameters, values)
	}

	// It holds what a model sent, and a person decides by it.
	description.Summary = oneLine(description.Summary)

	if description.Preview != nil {
		return
	}

	for _, parameter := range parameters {
		text, isText := values[parameter.Name].(string)

		if isText && (len(text) > maxSummaryText || strings.Contains(text, "\n")) {
			description.Preview = append(description.Preview, Block{Kind: TextBlock, Title: parameter.Name, Text: text})
		}
	}
}

// summarize takes the subjects, or else the first text there is.
func summarize(parameters []Parameter, values map[string]any) string {
	var subjects []string
	firstText := ""

	for _, parameter := range parameters {
		if items, isList := values[parameter.Name].([]any); isList && parameter.Subject {
			for _, item := range items {
				subjects = append(subjects, fmt.Sprint(item))
			}
		}

		text, isText := values[parameter.Name].(string)

		if !isText || text == "" {
			continue
		}

		text, _, _ = strings.Cut(strings.TrimSpace(text), "\n")

		if parameter.Subject {
			subjects = append(subjects, text)
		}

		if firstText == "" {
			firstText = text
		}
	}

	if len(subjects) > 0 {
		return strings.Join(subjects, ", ")
	}

	return firstText
}

var separators = strings.NewReplacer("_", "", "-", "", " ", "", ".", "")

// plainName is a name without what models get wrong in names they know:
// case and separators, as in filePath or file-path for file_path.
func plainName(name string) string {
	return separators.Replace(strings.ToLower(strings.TrimSpace(name)))
}

// claimNames refuses names that could be taken for one another, as they are
// matched without regard to case and separators.
func claimNames(owners map[string]string, name string, aliases []string) error {
	for _, claimed := range append([]string{name}, aliases...) {
		if owner, isTaken := owners[plainName(claimed)]; isTaken {
			return fmt.Errorf("the name %s is taken by %s", claimed, owner)
		}

		owners[plainName(claimed)] = name
	}

	return nil
}

// didYouMean starts a next step with the candidate that was probably meant,
// when there is one.
func didYouMean(name string, candidates []string) string {
	if guess := closest(name, candidates); guess != "" {
		return "Did you mean " + guess + "? "
	}

	return ""
}

// closest returns the candidate that was probably meant, or an empty text
// when none is close, or two are as close.
func closest(name string, candidates []string) string {
	plain := plainName(name)

	// A name is short; anything longer is not a misspelling of one.
	if plain == "" || len(plain) > 100 {
		return ""
	}

	best, bestDistance, isTied := "", 0, false

	for _, candidate := range candidates {
		// Cells of a table can hold the same value many times.
		if candidate == best {
			continue
		}

		plainCandidate := plainName(candidate)
		length, candidateLength := utf8.RuneCountInString(plain), utf8.RuneCountInString(plainCandidate)

		// About one letter in three may be wrong, but never all of them. The
		// difference in length alone is that many letters.
		most := max(length, candidateLength) / 3
		distance := max(length-candidateLength, candidateLength-length)

		if distance <= most {
			distance = editDistance([]rune(plain), []rune(plainCandidate))
		}

		// A longer name often holds the right one, as url in page_url.
		if len(plain) >= 3 && len(plainCandidate) >= 3 && (strings.Contains(plain, plainCandidate) || strings.Contains(plainCandidate, plain)) {
			distance = min(distance, most)
		}

		if distance > most || best != "" && distance > bestDistance {
			continue
		}

		isTied = best != "" && distance == bestDistance
		best, bestDistance = candidate, distance
	}

	if isTied {
		return ""
	}

	return best
}

// editDistance counts the letters to add, drop, change or swap with their
// neighbor to turn one text into the other.
func editDistance(first, second []rune) int {
	distances := make([][]int, len(first)+1)

	for row := range distances {
		distances[row] = make([]int, len(second)+1)

		for column := range distances[row] {
			if row == 0 || column == 0 {
				distances[row][column] = row + column
				continue
			}

			change := 1

			if first[row-1] == second[column-1] {
				change = 0
			}

			distance := min(distances[row-1][column]+1, distances[row][column-1]+1, distances[row-1][column-1]+change)

			if row > 1 && column > 1 && first[row-1] == second[column-2] && first[row-2] == second[column-1] {
				distance = min(distance, distances[row-2][column-2]+1)
			}

			distances[row][column] = distance
		}
	}

	return distances[len(first)][len(second)]
}

// shorten keeps a name from the model short enough to repeat in an error.
func shorten(text string) string {
	const most = 60

	if len(text) <= most {
		return text
	}

	return strings.ToValidUTF8(text[:most], "") + "…"
}
