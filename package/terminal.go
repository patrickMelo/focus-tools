package tools

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"unicode"
)

// App is a set of commands with a name.
type App struct {
	Name         string
	Version      string
	About        string // one line for people
	Instructions string // for a model that uses it over MCP; optional
	Runner       *Runner
}

// Exit codes.
const (
	exitDone   = 0 // also for a result that is only a part, which the text says
	exitFailed = 1
	exitNotRun = 2 // wrong arguments, or the user said no
)

// Streams are where a program reads and writes.
type Streams struct {
	Input         io.Reader
	Output, Error io.Writer

	// IsInteractive means that a person reads Error and types into Input,
	// and can be asked.
	IsInteractive bool
}

// Main runs the program with the arguments it was started with and returns
// its exit code: 0, 1 when the command failed, or 2 when it did not run. Ctrl-C
// stops the command that runs.
func Main(app App) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	streams := Streams{Input: os.Stdin, Output: os.Stdout, Error: os.Stderr, IsInteractive: isTerminal(os.Stdin) && isTerminal(os.Stderr)}

	return app.Run(ctx, os.Args[1:], streams)
}

func isTerminal(file *os.File) bool {
	information, err := file.Stat()

	return err == nil && information.Mode()&os.ModeCharDevice != 0
}

// Run is Main with arguments and streams of one's own. The MCP server uses
// the standard ones all the same.
func (app App) Run(ctx context.Context, arguments []string, streams Streams) int {
	name := ""

	if len(arguments) > 0 {
		name, arguments = arguments[0], arguments[1:]
	}

	// A command of the program goes before what every program has.
	found, err := app.Runner.Commands.Find(name)

	if err == nil {
		return app.runCommand(ctx, found, arguments, streams)
	}

	switch strings.TrimLeft(name, "-") {
	case "", "h", "help":
		if len(arguments) > 0 {
			if arguments[0] == "mcp" && !app.hasOwn("mcp") {
				fmt.Fprint(streams.Output, app.mcpUsage())
				return exitDone
			}

			if found, err = app.Runner.Commands.Find(arguments[0]); err != nil {
				return app.refuse(err, "", streams)
			}

			fmt.Fprint(streams.Output, app.usage(found))
		} else {
			fmt.Fprint(streams.Output, app.overview())
		}

		return exitDone

	case "version":
		fmt.Fprintln(streams.Output, app.Name, cmp.Or(app.Version, "without a version"))
		return exitDone

	case "mcp":
		return app.serve(ctx, arguments, streams)
	}

	return app.refuse(err, "", streams)
}

// refuse says what is wrong with what was typed, and where to look.
func (app App) refuse(err error, commandName string, streams Streams) int {
	text := err.Error()
	var problem *Problem

	if errors.As(err, &problem) {
		text = app.reader().Problem(problem)
	}

	help := strings.TrimSpace(app.Name + " help " + commandName)
	fmt.Fprintf(streams.Error, "%s\nSee: %s\n", printable("Error: "+text), help)

	return exitNotRun
}

// reader names commands as they are typed.
func (app App) reader() Reader {
	return Reader{Terminal: true, Name: func(name string) (string, bool) {
		return app.Name + " " + name, app.hasOwn(name)
	}}
}

func (app App) hasOwn(name string) bool {
	_, err := app.Runner.Commands.Find(name)

	return err == nil
}

func (app App) serve(ctx context.Context, arguments []string, streams Streams) int {
	limit := 0

	if len(arguments) > 0 {
		if word := strings.TrimLeft(arguments[0], "-"); word == "h" || word == "help" {
			fmt.Fprint(streams.Output, app.mcpUsage())
			return exitDone
		}

		text, isLimit := strings.CutPrefix(strings.TrimLeft(strings.Join(arguments, "="), "-"), "limit=")
		number, err := strconv.Atoi(text)

		if !isLimit || err != nil || number < 1 {
			return app.refuse(errors.New("mcp takes only -limit, the most bytes of text in one result, such as -limit 12000"), "mcp", streams)
		}

		limit = number
	}

	server := Server{Name: app.Name, Version: app.Version, Instructions: app.Instructions, Runner: app.Runner, Limit: limit}

	if err := server.ServeStdio(ctx); err != nil {
		fmt.Fprintln(streams.Error, "Error: the MCP server stopped:", err)
		return exitFailed
	}

	return exitDone
}

func (app App) runCommand(ctx context.Context, called Command, words []string, streams Streams) int {
	given, err := readWords(called, words)

	if err != nil {
		return app.refuse(err, called.Name, streams)
	}

	if given.wantsHelp {
		fmt.Fprint(streams.Output, app.usage(called))
		return exitDone
	}

	// The helps for models would only be in the way of a person, but what
	// they type needs reading: "10" is a number.
	runner := *app.Runner
	runner.Without = []Help{RepeatNotes, SourceMarks}

	caller := Caller{Reader: app.reader(), Limit: NoLimit}

	// One reader for all questions, as it may read further than one answer.
	streams.Input = bufio.NewReader(streams.Input)

	if streams.IsInteractive {
		caller.Confirm, caller.Progress = streams.confirm, streams.showProgress
	} else {
		caller.Confirm = func(_ context.Context, text string) (bool, error) {
			return false, &Problem{What: "this asks first: " + text, Next: "Nobody can be asked here, so add -yes to agree"}
		}
	}

	if given.saysYes {
		caller.Confirm = func(context.Context, string) (bool, error) { return true, nil }
	}

	var output Output

	if call, _, err := runner.prepareSafely(called.Name, given.arguments); err != nil {
		output = runner.refusal(err, caller)
	} else {
		output = runner.Run(ctx, app.asksFirst(call), caller)
	}

	if streams.IsInteractive {
		fmt.Fprint(streams.Error, clearLine)
	}

	if given.wantsJSON {
		encoder := json.NewEncoder(streams.Output)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")

		if err := encoder.Encode(output.Display()); err != nil {
			fmt.Fprintln(streams.Error, "Error: the result cannot be written as JSON:", err)
			return exitFailed
		}
	} else if output.Outcome == NotRun {
		fmt.Fprintln(streams.Error, printable(output.Text))
	} else {
		fmt.Fprintln(streams.Output, printable(output.Text))
	}

	switch output.Outcome {
	case NotRun:
		return exitNotRun
	case Failed, Unsure:
		return exitFailed
	}

	return exitDone
}

// asksFirst makes a call that may destroy something ask the user, once its
// own checks are done, unless the command does so itself.
func (app App) asksFirst(call Call) Call {
	if call.Command.Effect != Destroys || call.Command.Confirms {
		return call
	}

	check := call.check

	call.check = func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}

		question := strings.TrimSpace(app.Name + " " + call.Command.Name + " " + call.Description.Summary)
		isAgreed, err := Confirm(ctx, question+": this may not be undone. Go on?")

		if err == nil && !isAgreed {
			err = &Problem{What: "you did not agree, so nothing was done"}
		}

		return err
	}

	return call
}

const clearLine = "\r\x1b[K"

func (streams Streams) showProgress(done, total float64, message string) {
	text := formatNumber(done)

	if total > 0 {
		text = fmt.Sprintf("%.0f%%", 100*done/total)
	}

	fmt.Fprint(streams.Error, clearLine, printable(strings.ReplaceAll(text+" "+message, "\n", " ")))
}

func (streams Streams) confirm(ctx context.Context, text string) (bool, error) {
	fmt.Fprintf(streams.Error, "%s%s [y/N] ", clearLine, printable(text))
	answers := make(chan string, 1)

	// Reading cannot be stopped, but the program ends when the context does.
	go func() {
		line, _ := bufio.NewReader(streams.Input).ReadString('\n')
		answers <- strings.ToLower(strings.TrimSpace(line))
	}()

	select {
	case answer := <-answers:
		return answer == "y" || answer == "yes", nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// printable takes out what would control the terminal, as the text may be
// from a page or a file.
func printable(text string) string {
	return strings.Map(func(character rune) rune {
		if unicode.IsControl(character) && character != '\n' && character != '\t' || isReordering(character) {
			return -1
		}

		return character
	}, withoutTerminalCodes(text))
}

// ------------------------------------------------------- Reading what is typed

type typed struct {
	arguments                     json.RawMessage
	wantsHelp, wantsJSON, saysYes bool
}

func flagName(argument string) string { return strings.ReplaceAll(argument, "_", "-") }

// readWords turns the words after a command into its arguments. Flags have
// one dash or two, with their value after = or as the next word.
func readWords(called Command, words []string) (typed, error) {
	var given typed
	values := map[string]any{}
	positional := byPosition(called.Parameters)
	onlyValues := false

	set := func(parameter Parameter, value string) error {
		if parameter.List {
			list, _ := values[parameter.Name].([]string)
			values[parameter.Name] = append(list, value)

			return nil
		}

		if _, isTwice := values[parameter.Name]; isTwice {
			return fmt.Errorf("%s is given twice", flagName(parameter.Name))
		}

		values[parameter.Name] = value

		return nil
	}

	for index := 0; index < len(words); index++ {
		word := words[index]

		if word == "--" && !onlyValues {
			onlyValues = true
			continue
		}

		_, numberError := strconv.ParseFloat(word, 64)

		if onlyValues || !strings.HasPrefix(word, "-") || word == "-" || numberError == nil {
			if len(positional) == 0 {
				return typed{}, fmt.Errorf("%q is one value too many", word)
			}

			if err := set(positional[0], word); err != nil {
				return typed{}, err
			}

			// A list takes all the values that are left.
			if !positional[0].List {
				positional = positional[1:]
			}

			continue
		}

		name, value, hasValue := strings.Cut(strings.TrimLeft(word, "-"), "=")
		parameter, isKnown := findParameter(called, name)

		if !isKnown {
			isOn := !hasValue || value == "true"

			switch name {
			case "h", "help":
				given.wantsHelp = isOn
			case "json":
				given.wantsJSON = isOn
			case "yes", "y":
				given.saysYes = isOn
			default:
				return typed{}, fmt.Errorf("%s has no flag -%s", called.Name, name)
			}

			if !isOn && value != "false" {
				return typed{}, fmt.Errorf("-%s can only be true or false", name)
			}

			continue
		}

		if !hasValue && parameter.Type == Boolean {
			value, hasValue = "true", true
		}

		if !hasValue {
			if index++; index == len(words) {
				return typed{}, fmt.Errorf("-%s needs a value", name)
			}

			value = words[index]
		}

		if err := set(parameter, value); err != nil {
			return typed{}, err
		}

		// A flag may also give what has a place.
		if !parameter.List {
			positional = slices.DeleteFunc(positional, func(other Parameter) bool { return other.Name == parameter.Name })
		}
	}

	given.arguments = encode(values)

	return given, nil
}

func findParameter(called Command, name string) (Parameter, bool) {
	index := slices.IndexFunc(called.Parameters, func(parameter Parameter) bool {
		return flagName(parameter.Name) == flagName(name)
	})

	if index < 0 {
		return Parameter{}, false
	}

	return called.Parameters[index], true
}

// --------------------------------------------------------------------- Help

func (app App) overview() string {
	var output strings.Builder

	if app.About != "" {
		fmt.Fprintf(&output, "%s\n\n", app.About)
	}

	fmt.Fprintf(&output, "Usage: %s <command> [arguments]\n\n", app.Name)
	table := tabwriter.NewWriter(&output, 0, 0, 3, ' ', 0)

	for _, listed := range app.Runner.Commands.All() {
		description, _, _ := strings.Cut(listed.Description, "\n")
		fmt.Fprintf(table, "  %s\t%s\n", listed.Name, description)
	}

	fmt.Fprintf(table, "  mcp\tServe these commands to a model, over MCP\n")
	table.Flush()
	fmt.Fprintf(&output, "\nMore about one: %s help <command>\n", app.Name)

	return output.String()
}

func (app App) mcpUsage() string {
	return fmt.Sprintf(`Serve these commands to a model, over MCP

Usage: %s mcp [flags]

  -limit   integer   The most bytes of text in one result (default: %d)
`, app.Name, DefaultLimit)
}

func (app App) usage(explained Command) string {
	var output strings.Builder
	fmt.Fprintf(&output, "%s\n\nUsage: %s %s", explained.Description, app.Name, explained.Name)

	for _, parameter := range byPosition(explained.Parameters) {
		word := "<" + flagName(parameter.Name) + ">"

		if parameter.List {
			word += "..."
		}

		if !parameter.Required {
			word = "[" + word + "]"
		}

		output.WriteString(" " + word)
	}

	output.WriteString(" [flags]\n\n")
	table := tabwriter.NewWriter(&output, 0, 0, 3, ' ', 0)

	for _, parameter := range explained.Parameters {
		kind := string(parameter.Type)

		if parameter.Choices != nil {
			kind = strings.Join(parameter.Choices, "|")
		}

		if parameter.List {
			kind += ", may be repeated"
		}

		help := parameter.Help

		switch {
		case parameter.Required:
			help += " (required)"
		case parameter.Default != nil:
			help += fmt.Sprintf(" (default: %v)", parameter.Default)
		}

		fmt.Fprintf(table, "  -%s\t%s\t%s\n", flagName(parameter.Name), kind, strings.TrimSpace(help))
	}

	fmt.Fprintf(table, "  -json\t\tWrite the result as JSON\n")

	if explained.Effect != Reads {
		fmt.Fprintf(table, "  -yes\t\tAnswer yes if it asks first\n")
	}

	table.Flush()

	return output.String()
}
