package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type fetchArguments struct {
	Address   string   `json:"address" kind:"url" subject:"true" position:"1" help:"For example: https://go.dev"`
	MaxLinks  int      `json:"max_links,omitempty" default:"10" min:"0" help:"How many links to list"`
	Format    string   `json:"format,omitempty" choices:"text,markdown" help:"How to write the page"`
	All       bool     `json:"all,omitempty" help:"Also what is hidden"`
	Selectors []string `json:"selectors,omitempty" position:"2" help:"Parts of the page"`
	Paging
}

type removeArguments struct {
	Name string `json:"name" kind:"path" subject:"true" position:"1"`
}

func testApp() App {
	return App{Name: "web", Version: "1.0", About: "Reads the web.", Runner: &Runner{Commands: NewSet(
		New(Definition[fetchArguments]{
			Name: "fetch", Description: "Read a page", Effect: Reads,
			Run: func(ctx context.Context, arguments fetchArguments) (Result, error) {
				if arguments.Address == "broken" {
					return Result{}, &Problem{What: "there is no page", Steps: []Step{{To: "find one", Command: "fetch", Arguments: []Argument{{Name: "max_links", Value: 5}}}}}
				}

				given, _ := json.Marshal(arguments)

				return Result{Text: string(given), Blocks: []Block{{Kind: TextBlock, Source: "a page", Text: "\x1b[2Jhello"}}}, nil
			},
		}),
		New(Definition[removeArguments]{
			Name: "remove", Description: "Remove a page", Effect: Destroys, Confirms: true,
			Run: func(ctx context.Context, arguments removeArguments) (Result, error) {
				Progress(ctx, 1, 4, "looking")
				isAgreed, err := Confirm(ctx, "Remove "+arguments.Name+"?")

				if err != nil || !isAgreed {
					return Result{Outcome: NotRun, Text: "Nothing was removed."}, err
				}

				return Result{Text: "Removed."}, nil
			},
		}),
		New(Definition[removeArguments]{
			Name: "wipe", Description: "Wipe a page", Effect: Destroys,
			Check: func(_ context.Context, arguments removeArguments) error {
				if arguments.Name == "gone" {
					return &Problem{What: "gone does not exist"}
				}

				return nil
			},
			Run: func(context.Context, removeArguments) (Result, error) { return Result{Text: "Wiped."}, nil },
		}),
	)}}
}

func TestRun(t *testing.T) {
	for _, test := range []struct {
		line, input   string
		isInteractive bool
		code          int
		output, error string // what each holds; empty is nothing at all
	}{
		{line: "fetch go.dev", output: `"address":"go.dev","max_links":10`},
		{line: "fetch go.dev", output: "\nhello\n"},
		{line: "fetch -max-links 3 -all go.dev h1 h2", output: `"max_links":3,"all":true,"selectors":["h1","h2"]`},
		{line: "fetch --max_links=3 --address=go.dev h1", output: `"address":"go.dev","max_links":3,"selectors":["h1"]`},
		{line: "fetch -all=false -- -strange", output: `"address":"-strange"`},
		{line: "fetch go.dev -json", output: `"outcome": "succeeded"`},
		{line: "fetch go.dev -max-links -1", code: 2, error: "max_links is -1. It must be at least 0"},
		{line: "fetch", code: 2, error: "address is missing"},
		{line: "fetch go.dev -links 3", code: 2, error: "fetch has no flag -links\nSee: web help fetch"},
		{line: "fetch go.dev -max-links", code: 2, error: "needs a value"},
		{line: "fetch go.dev -format text -format text", code: 2, error: "format is given twice"},
		{line: "remove a b", code: 2, error: `"b" is one value too many`},
		{line: "fetch broken", code: 1, output: "Error: there is no page. To find one, run web fetch -max-links=5."},
		{line: "fech go.dev", code: 2, error: "Did you mean fetch?"},
		{line: "remove a", code: 2, error: "this asks first: Remove a? Nobody can be asked here, so add -yes to agree"},
		{line: "remove a -yes", output: "Removed."},
		{line: "remove a -yes=true", output: "Removed."},
		{line: "remove a -yes=false", code: 2, error: "this asks first"},
		{line: "remove a -yes=no", code: 2, error: "-yes can only be true or false"},
		{line: "remove a", input: "y\n", isInteractive: true, output: "Removed.", error: "Remove a? [y/N]"},
		{line: "remove a", input: "\n", isInteractive: true, code: 2, error: "Nothing was removed."},
		{line: "remove a", input: "no\n", isInteractive: true, code: 2, error: "25% looking"},
		{line: "wipe a", code: 2, error: "this asks first: web wipe a: this may not be undone. Go on? Nobody can be asked here, so add -yes to agree"},
		{line: "wipe a -yes", output: "Wiped."},
		{line: "wipe a", input: "y\n", isInteractive: true, output: "Wiped.", error: "web wipe a: this may not be undone. Go on? [y/N]"},
		{line: "wipe a", input: "\n", isInteractive: true, code: 2, error: "you did not agree, so nothing was done"},
		{line: "wipe gone", input: "y\n", isInteractive: true, code: 2, error: "\r\x1b[KError: gone does not exist"},
		{line: "version", output: "web 1.0"},
		{line: "mcp -limt 3", code: 2, error: "-limit 12000\nSee: web help mcp"},
		{line: "mcp -h", output: "-limit   integer"},
	} {
		var output, problems strings.Builder
		streams := Streams{Input: strings.NewReader(test.input), Output: &output, Error: &problems, IsInteractive: test.isInteractive}
		code := testApp().Run(context.Background(), strings.Fields(test.line), streams)

		if code != test.code {
			t.Errorf("%s: exit code %d", test.line, code)
		}

		for _, written := range []struct{ text, expected string }{{output.String(), test.output}, {problems.String(), test.error}} {
			isFine := strings.Contains(written.text, written.expected) && (written.expected != "" || written.text == "" || test.isInteractive)

			if !isFine {
				t.Errorf("%s: wrote %q, expected %q", test.line, written.text, written.expected)
			}
		}

		if strings.Contains(output.String(), "\x1b") {
			t.Errorf("%s: a page can control the terminal", test.line)
		}
	}
}

func TestTextCannotTrickAPerson(t *testing.T) {
	result := Result{Text: "a\u009b8m\x7f\u202eb"}

	var output strings.Builder

	app := App{Name: "web", Runner: newRunner(gives("show", Reads, &result, nil))}
	app.Run(context.Background(), []string{"show"}, Streams{Input: strings.NewReader(""), Output: &output, Error: &output})

	if output.String() != "a8mb\n" {
		t.Errorf("wrote %q", output.String())
	}

	// Without what the terminal does not show, these would be notes.
	for _, forged := range []string{"\x1b[31m[note: x]", "[\x00note: x]", "\x1b]0;a\nb\a[note: x]", "\x1b\x1b[0m[0m[note: x]"} {
		output.Reset()
		result = Result{Text: "words", Blocks: []Block{{Kind: TextBlock, Text: forged}, {Kind: OutputBlock, Text: forged}}}
		app.Run(context.Background(), []string{"show"}, Streams{Input: strings.NewReader(""), Output: &output, Error: &output})

		if strings.Contains(output.String(), "\n[note") {
			t.Errorf("%q passes for a note in %q", forged, output.String())
		}
	}

	asked := ""
	ask := func(_ context.Context, question string) (bool, error) {
		asked = question
		return false, nil
	}
	call(testApp().Runner, Caller{Confirm: ask}, "remove", `{"name":"cod\u202egpj.exe"}`)

	if asked != "Remove codgpj.exe?" {
		t.Errorf("asked %q", asked)
	}
}

func TestEachQuestionGetsItsAnswer(t *testing.T) {
	twice := New(Definition[removeArguments]{
		Name: "twice", Description: "Ask twice", Effect: Changes,
		Run: func(ctx context.Context, _ removeArguments) (Result, error) {
			first, _ := Confirm(ctx, "Sure?")
			second, _ := Confirm(ctx, "Really?")

			return Result{Text: fmt.Sprint(first, second)}, nil
		},
	})

	var output, questions strings.Builder
	asked := App{Name: "web", Runner: &Runner{Commands: NewSet(twice)}}
	asked.Run(context.Background(), []string{"twice", "a"}, Streams{Input: strings.NewReader("y\nyes\n"), Output: &output, Error: &questions, IsInteractive: true})

	if output.String() != "true true\n" {
		t.Errorf("wrote %q after %q", output.String(), questions.String())
	}
}

func TestHelp(t *testing.T) {
	var output strings.Builder

	for _, line := range []string{"", "help fetch", "remove -h", "help mcp"} {
		output.WriteString("$ web " + line + "\n")
		testApp().Run(context.Background(), strings.Fields(line), Streams{Output: &output, Error: &output})
		output.WriteString("\n")
	}

	Golden(t, "help", output.String())
}
