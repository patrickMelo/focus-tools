package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The commands below have the arguments and the feedback of tools an agent
// has, to show that a definition can hold all that is needed before a call
// runs: the line that names it, how much it does, what the user approves.

type pathArgument struct {
	Path string `json:"path" kind:"path" subject:"true" position:"1" alias:"file,file_path" help:"For example: source/main.go"`
}

type editArguments struct {
	pathArgument
	Old string `json:"old_string" min:"1" help:"The text to replace, exactly as in the file"`
	New string `json:"new_string" help:"The text to put in its place"`
}

type readArguments struct {
	pathArgument
	Offset int `json:"offset,omitempty" min:"1" help:"First line to show"`
}

type searchArguments struct {
	Pattern string `json:"pattern" min:"1" position:"1" help:"A regular expression"`
	Path    string `json:"path,omitempty" default:"." kind:"path" subject:"true" help:"Where to look"`
}

type shellArguments struct {
	Command string `json:"command" min:"1" position:"1" help:"For example: go test ./..."`
}

// done is the Run of a command that has nothing to do.
func done[Arguments any](context.Context, Arguments) (Result, error) {
	return Result{Text: "done"}, nil
}

func countLines(text string) int { return strings.Count(strings.TrimSuffix(text, "\n"), "\n") + 1 }

func toolbox() Set {
	return NewSet(
		New(Definition[readArguments]{
			Name: "read", Description: "Read a file", Effect: Reads, Local: true, Aliases: []string{"cat", "view_file"},
			Describe: func(arguments readArguments) Description {
				if arguments.Offset > 1 {
					return Description{Measure: fmt.Sprintf("from line %d", arguments.Offset)}
				}

				return Description{}
			},
			Run: done,
		}),
		New(Definition[editArguments]{
			Name: "edit", Description: "Replace a text in a file", Effect: Changes, Local: true,
			Describe: func(arguments editArguments) Description {
				return Description{
					Measure: fmt.Sprintf("+%d −%d", countLines(arguments.New), countLines(arguments.Old)),
					Preview: []Block{{Kind: DiffBlock, Path: arguments.Path, Before: arguments.Old, After: arguments.New}},
				}
			},
			Check: func(_ context.Context, arguments editArguments) error {
				if number, line, isFound := StandIn(arguments.New, nil); isFound {
					return &Problem{What: fmt.Sprintf("line %d of new_string, %q, stands for code it leaves out", number, line), Next: "Give the whole new text"}
				}

				return nil
			},
			Run: done,
		}),
		New(Definition[searchArguments]{
			Name: "search", Description: "Search in files", Effect: Reads, Local: true, Aliases: []string{"grep"},
			Describe: func(arguments searchArguments) Description {
				if arguments.Path == "." {
					return Description{Summary: arguments.Pattern}
				}

				return Description{Summary: arguments.Pattern + " in " + arguments.Path}
			},
			Run: done,
		}),
		New(Definition[shellArguments]{
			Name: "shell", Description: "Run a command", Effect: Destroys,
			Subjects: func(arguments shellArguments) Subjects {
				if strings.ContainsAny(arguments.Command, ";&|`$><\n") {
					return Subjects{Unknown: true}
				}

				return Subjects{List: []Subject{{Kind: "command", Value: arguments.Command}}}
			},
			Run: done,
		}),
	)
}

func TestCallsAreDescribedBeforeTheyRun(t *testing.T) {
	path := func(value string) Subjects { return Subjects{List: []Subject{{Kind: "path", Value: value}}} }

	for _, test := range []struct {
		name, arguments string
		description     Description
		subjects        Subjects
	}{
		{"read", `{"path":"a.go","offset":40}`, Description{Summary: "a.go", Measure: "from line 40"}, path("a.go")},
		{"cat", `{"file_path":"a.go"}`, Description{Summary: "a.go"}, path("a.go")},
		{"edit", `{"path":"a.go","old_string":"x","new_string":"y\nz"}`, Description{
			Summary: "a.go", Measure: "+2 −1", Preview: []Block{{Kind: DiffBlock, Path: "a.go", Before: "x", After: "y\nz"}},
		}, path("a.go")},
		{"search", `{"pattern":"func main"}`, Description{Summary: "func main"}, path(".")},
		{"search", `{"pattern":"func main","path":"source"}`, Description{Summary: "func main in source"}, path("source")},
		{"shell", `{"command":"go test ./..."}`, Description{Summary: "go test ./..."}, Subjects{List: []Subject{{Kind: "command", Value: "go test ./..."}}}},
		{"shell", `{"command":"cd x\nrm y"}`, Description{Summary: "cd x", Preview: []Block{{Kind: TextBlock, Title: "command", Text: "cd x\nrm y"}}}, Subjects{Unknown: true}},
	} {
		call, err := toolbox().Prepare(test.name, json.RawMessage(test.arguments))

		if err != nil {
			t.Errorf("%s: %v", test.name, err)
			continue
		}

		if !reflect.DeepEqual(call.Description, test.description) || !reflect.DeepEqual(call.Subjects, test.subjects) {
			t.Errorf("%s %s: %+v, %+v", test.name, test.arguments, call.Description, call.Subjects)
		}
	}
}

// Who approves a call must see all it acts on, as it is.
func TestSummaryHidesNothing(t *testing.T) {
	type tidyArguments struct {
		Reason string   `json:"reason"`
		Paths  []string `json:"paths" kind:"path" subject:"true"`
	}

	tidy := New(Definition[tidyArguments]{Name: "tidy", Description: "Test", Effect: Destroys, Run: done[tidyArguments]})
	call, err := tidy.Prepare(json.RawMessage(`{"reason":"tidy up","paths":["a","cod\u202egpj.exe\r\u001b[8m","/home"]}`))

	if expected := "a, cod gpj.exe  [8m, /home"; err != nil || call.Description.Summary != expected {
		t.Errorf("%q, %v, expected %q", call.Description.Summary, err, expected)
	}
}

// A subject that was left out is not the same as none: the user must be asked.
func TestLeftOutSubjectIsUnknown(t *testing.T) {
	type arguments struct {
		Path string `json:"path,omitempty" subject:"true"`
	}

	listing := New(Definition[arguments]{Name: "list", Description: "List", Effect: Reads, Run: done})
	call, err := listing.Prepare(nil)

	if err != nil || !call.Subjects.Unknown {
		t.Errorf("%v, %+v", err, call.Subjects)
	}
}

func TestCheckRefusesBeforeRunning(t *testing.T) {
	call, err := toolbox().Prepare("edit", json.RawMessage(`{"path":"a.go","old_string":"x","new_string":"a\n// ... existing code ..."}`))

	if err != nil {
		t.Fatal(err)
	}

	if err := call.Check(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "line 2 of new_string") {
		t.Errorf("check: %v", err)
	}
}

func TestFind(t *testing.T) {
	for name, expected := range map[string]string{"read": "read", "Read": "read", "viewFile": "read", "grep": "search"} {
		if found, err := toolbox().Find(name); err != nil || found.Name != expected {
			t.Errorf("%s: %s, %v", name, found.Name, err)
		}
	}

	for name, expected := range map[string]string{
		"serach": "there is no command serach. Did you mean search? The commands are read, edit, search, shell.",
		"browse": "there is no command browse. The commands are read, edit, search, shell.",
	} {
		if _, err := toolbox().Find(name); err == nil || err.Error() != expected {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The schema is compared whole: a change to it costs every user a slow first
// request, so it should never come as a surprise.
func TestSchema(t *testing.T) {
	expected := `{"type":"object","properties":{` +
		`"path":{"type":"string","description":"The file, as <folder>/<name>"},` +
		`"pattern":{"type":"string","maxLength":10},` +
		`"depth":{"type":"integer","minimum":1,"maximum":3},` +
		`"limit":{"type":"integer","default":100,"minimum":1,"maximum":1000},` +
		`"scale":{"type":"number","minimum":0.5},` +
		`"show_hidden":{"type":"boolean"},` +
		`"order":{"type":"string","enum":["name","size","newest first"]},` +
		`"tags":{"type":"array","items":{"type":"string"},"maxItems":3},` +
		`"lines":{"type":"array","items":{"type":"integer"}}},"required":["path"]}`

	if schema := string(sample(new(sampleArguments)).Schema()); schema != expected || !json.Valid([]byte(schema)) {
		t.Errorf("schema %s", schema)
	}
}

func TestAdvice(t *testing.T) {
	advice := strings.Join(NewSet(sample(new(sampleArguments))).Advice(), "\n")

	for _, expected := range []string{"sample: 9 arguments", "sample: pattern has no help."} {
		if !strings.Contains(advice, expected) {
			t.Errorf("no %q in %s", expected, advice)
		}
	}

	if advice := toolbox().Advice(); advice != nil {
		t.Errorf("advice on good commands: %q", advice)
	}

	if costs := toolbox().Costs(); len(costs) != 4 || costs[0].Name != "read" || costs[0].Tokens < 20 {
		t.Errorf("costs %+v", costs)
	}
}

func TestReader(t *testing.T) {
	problem := &Problem{
		What:  "main.go has 90 lines",
		Steps: []Step{{To: "read on", Arguments: []Argument{{"offset", 41}}}, {Command: "search", Arguments: []Argument{{"pattern", "it's $(x)"}}}},
	}

	prefixed := func(name string) (string, bool) { return "files__" + name, true }
	notOffered := func(name string) (string, bool) { return "", false }

	for _, test := range []struct {
		reader   Reader
		expected string
	}{
		{Reader{}, `main.go has 90 lines. To read on, call this again with offset 41 and the rest unchanged. Call search with pattern "it's $(x)".`},
		{Reader{Name: prefixed}, `main.go has 90 lines. To read on, call this again with offset 41 and the rest unchanged. Call files__search with pattern "it's $(x)".`},
		{Reader{Name: notOffered}, `main.go has 90 lines. To read on, call this again with offset 41 and the rest unchanged.`},
		{Reader{Terminal: true}, `main.go has 90 lines. To read on, run this again with -offset=41. Run search -pattern='it'\''s $(x)'.`},
	} {
		if text := test.reader.Problem(problem); text != test.expected {
			t.Errorf("%s", text)
		}
	}
}

func TestWrongDefinitionsPanic(t *testing.T) {
	refuses := func(name, expected string, define func()) {
		t.Helper()

		defer func() {
			if message := fmt.Sprint(recover()); !strings.Contains(message, expected) {
				t.Errorf("%s: %s", name, message)
			}
		}()

		define()
	}

	refuses("no effect", "the effect must be", func() {
		New(Definition[struct{}]{Name: "x", Description: "x", Run: done})
	})
	refuses("a change with Paging", "only a command that reads", func() {
		New(Definition[listArguments]{Name: "x", Description: "x", Effect: Changes, Run: done})
	})
	refuses("same command twice", "is taken by", func() { NewSet(toolbox().commands[0], toolbox().commands[0]) })

	refusesArguments(t, struct {
		Name string
	}{}, "cannot be the name")
	refusesArguments(t, struct {
		Name map[string]string `json:"name"`
	}{}, "cannot be a map")
	refusesArguments(t, struct {
		First  string `json:"file_name"`
		Second string `json:"other" alias:"filename"`
	}{}, "is taken by file_name")
	refusesArguments(t, struct {
		Order string `json:"order" choices:"a,b" default:"c"`
	}{}, "is not allowed")
	refusesArguments(t, struct {
		First  string `json:"first,omitempty" position:"1"`
		Second string `json:"second" position:"2"`
	}{}, "cannot come after first")
	refusesArguments(t, struct {
		Count int `json:"count" min:"5" max:"1"`
	}{}, "min is more than max")
}

func refusesArguments[Arguments any](t *testing.T, _ Arguments, expected string) {
	t.Helper()

	if _, err := readParameters(reflect.TypeFor[Arguments]()); err == nil || !strings.Contains(err.Error(), expected) {
		t.Errorf("wanted %q, got %v", expected, err)
	}
}

type sampleArguments struct {
	Path    string   `json:"path" kind:"path" alias:"file,filename" help:"The file, as <folder>/<name>"`
	Pattern string   `json:"pattern,omitempty" max:"10"`
	Depth   int      `json:"depth,omitempty" min:"1" max:"3" clamp:"true"`
	Limit   int      `json:"limit,omitempty" default:"100" min:"1" max:"1000"`
	Scale   float64  `json:"scale,omitempty" min:"0.5"`
	Hidden  bool     `json:"show_hidden,omitempty"`
	Order   string   `json:"order,omitempty" choices:"name,size,newest first"`
	Tags    []string `json:"tags,omitempty" max:"3"`
	Lines   []int    `json:"lines,omitempty"`
}

// sample returns a command that keeps what it was run with.
func sample(received *sampleArguments) Command {
	return New(Definition[sampleArguments]{
		Name: "sample", Description: "A sample", Effect: Reads,
		Run: func(_ context.Context, arguments sampleArguments) (Result, error) {
			*received = arguments
			return Result{}, nil
		},
	})
}

func TestAcceptedArguments(t *testing.T) {
	with := func(change func(*sampleArguments)) sampleArguments {
		arguments := sampleArguments{Path: "a.go", Limit: 100}
		change(&arguments)

		return arguments
	}

	plain := with(func(*sampleArguments) {})

	for raw, expected := range map[string]sampleArguments{
		`{"path":"a.go"}`: plain,

		// Names.
		`{"file":"a.go"}`:                        plain,
		`{"Path":"a.go"}`:                        plain,
		`{"path":"a.go","file":"a.go"}`:          plain,
		`{"path":"a.go","file":null}`:            plain,
		`{"path":"a.go","showHidden":true}`:      with(func(a *sampleArguments) { a.Hidden = true }),
		`{"path":"a.go","show-hidden":"True"}`:   with(func(a *sampleArguments) { a.Hidden = true }),
		`"{\"path\":\"a.go\"}"`:                  plain,
		`{"path":" a.go\n"}`:                     plain,
		`{"path":"\"a.go\""}`:                    plain,
		"{\"path\":\"`a.go`\"}":                  plain,
		`{"path":"'\"a.go\"'"}`:                  plain,
		`{"path":["a.go"]}`:                      plain,
		`{"path":"\"a.go\" \"b.go\""}`:           with(func(a *sampleArguments) { a.Path = `"a.go" "b.go"` }),
		`{"path":"a.go","pattern":" \"x\" "}`:    with(func(a *sampleArguments) { a.Pattern = ` "x" ` }),
		`{"path":"a.go","pattern":2024}`:         with(func(a *sampleArguments) { a.Pattern = "2024" }),
		`{"path":"a.go","pattern":"éééééééééé"}`: with(func(a *sampleArguments) { a.Pattern = "éééééééééé" }),

		// Numbers.
		`{"path":"a.go","limit":"40"}`: with(func(a *sampleArguments) { a.Limit = 40 }),
		`{"path":"a.go","limit":40.0}`: with(func(a *sampleArguments) { a.Limit = 40 }),
		`{"path":"a.go","limit":null}`: plain,
		`{"path":"a.go","limit":""}`:   plain,
		`{"path":"a.go","scale":1.5}`:  with(func(a *sampleArguments) { a.Scale = 1.5 }),
		`{"path":"a.go","depth":10}`:   with(func(a *sampleArguments) { a.Depth = 3 }),

		// Choices and lists.
		`{"path":"a.go","order":"Size"}`:         with(func(a *sampleArguments) { a.Order = "size" }),
		`{"path":"a.go","order":"newest_first"}`: with(func(a *sampleArguments) { a.Order = "newest first" }),
		`{"path":"a.go","order":""}`:             plain,
		`{"path":"a.go","tags":["x","y"]}`:       with(func(a *sampleArguments) { a.Tags = []string{"x", "y"} }),
		`{"path":"a.go","tags":"x"}`:             with(func(a *sampleArguments) { a.Tags = []string{"x"} }),
		`{"path":"a.go","tags":"[\"x\",\"y\"]"}`: with(func(a *sampleArguments) { a.Tags = []string{"x", "y"} }),
		`{"path":"a.go","lines":["1",2]}`:        with(func(a *sampleArguments) { a.Lines = []int{1, 2} }),
	} {
		var received sampleArguments
		call, err := sample(&received).Prepare(json.RawMessage(raw))

		if err != nil {
			t.Errorf("%s: %v", raw, err)
			continue
		}

		call.Run(context.Background())

		if !reflect.DeepEqual(received, expected) {
			t.Errorf("%s: %+v", raw, received)
		}
	}
}

func TestRefusedArguments(t *testing.T) {
	for raw, expected := range map[string]string{
		``:     "path is missing. The arguments are path, pattern (optional)",
		`{}`:   "path is missing.",
		`null`: "path is missing.",
		`[]`:   "the arguments are not a JSON object. Send one JSON object.",

		`{"path":""}`:       "path is missing.",
		`{"path":"\"\""}`:   "path is empty. Send the path.",
		`{"path":"a.go`:     "stop in the middle, after 13 bytes, so the call was probably cut off. Send the call again, whole. If it holds a long text, send less at a time.\nThey end with: {\"path\":\"a.go",
		`{"path":"a.go"} x`: "there is more after the JSON object",
		`{"path":a.go}`:     "not valid JSON",

		`{"path":"a.go","patern":"x"}`:             "there is no argument patern. Did you mean pattern? The arguments are",
		`{"path":"a.go","zzz":"x"}`:                "there is no argument zzz. The arguments are",
		`{"path":"a.go","file":"b.go"}`:            "path is given twice, with different values.",
		`{"path":["a.go","b.go"]}`:                 "path cannot be a list or an object. Send a text.",
		`{"path":[null]}`:                          "path holds a null.",
		`{"path":"a.go","limit":"many"}`:           `limit cannot be "many". Send a whole number, such as 10.`,
		`{"path":"a.go","limit":1.5}`:              `limit cannot be "1.5".`,
		`{"path":"a.go","limit":1e300}`:            "limit cannot be",
		`{"path":"a.go","limit":"NaN"}`:            "limit cannot be",
		`{"path":"a.go","limit":0}`:                "limit is 0. It must be at least 1.",
		`{"path":"a.go","limit":1001}`:             "limit is 1001. It must be at most 1000.",
		`{"path":"a.go","scale":0.1}`:              "scale is 0.1. It must be at least 0.5.",
		`{"path":"a.go","show_hidden":"maybe"}`:    "Send true or false.",
		`{"path":"a.go","pattern":"01234567890"}`:  "pattern has 11 characters. It must have at most 10 characters.",
		`{"path":"a.go","order":"sise"}`:           `order cannot be "sise". Did you mean size? Send one of: name, size, newest first.`,
		`{"path":"a.go","tags":["a","b","c","d"]}`: "tags has 4 items. It must have at most 3 items.",
	} {
		_, err := sample(new(sampleArguments)).Prepare(json.RawMessage(raw))

		if err == nil || !strings.Contains(err.Error(), expected) {
			t.Errorf("%s: %v", raw, err)
		}

		if problem, isProblem := err.(*Problem); !isProblem || problem.Next == "" {
			t.Errorf("%s: no next step in %v", raw, err)
		}
	}
}

func TestClampIsReported(t *testing.T) {
	call, err := sample(new(sampleArguments)).Prepare(json.RawMessage(`{"path":"a.go","depth":10}`))

	if err != nil || len(call.Notes) != 1 || call.Notes[0] != "depth was 10, but 3 is the most allowed, so that was used." {
		t.Errorf("%v, notes %q", err, call.Notes)
	}
}

func TestSameCallHasSameKey(t *testing.T) {
	var keys []string

	for _, raw := range []string{`{"path":"a.go","depth":2}`, `{ "depth": "2", "file": "\"a.go\"", "limit": 100 }`} {
		call, err := sample(new(sampleArguments)).Prepare(json.RawMessage(raw))

		if err != nil {
			t.Fatal(err)
		}

		keys = append(keys, call.Key())
	}

	if keys[0] != keys[1] || keys[0] != `sample {"path":"a.go","depth":2,"limit":100}` {
		t.Errorf("keys %q", keys)
	}
}

// Whatever is sent, there is an answer, and arguments that were accepted are
// accepted again as the same call.
func FuzzPrepare(f *testing.F) {
	for _, raw := range []string{
		`{"path":"a.go","tags":"[\"x\"]","lines":["1",2],"scale":"1.5"}`,
		`{"path":"'\"a.go\"'","depth":-4,"order":"SIZE","show_hidden":"TRUE"}`,
		`"{\"file\":[\"a\"]}"`, `{"path":"\"\\\"a\\\"\""}`, `{"path":`, `[[]]`, `{"limit":{}}`, "{\"path\":\"\xff\"}",
	} {
		f.Add(raw)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		tested := sample(new(sampleArguments))
		call, err := tested.Prepare(json.RawMessage(raw))

		if err != nil {
			if problem := err.(*Problem); problem.What == "" || problem.Next == "" {
				t.Fatalf("%q: half a problem: %v", raw, err)
			}

			return
		}

		again, err := tested.Prepare(call.Arguments)

		if err != nil || again.Key() != call.Key() || len(again.Notes) != 0 {
			t.Fatalf("%q: %s became %s (%v, %q)", raw, call.Key(), again.Key(), err, again.Notes)
		}
	})
}

func TestIsStandIn(t *testing.T) {
	for line, expected := range map[string]bool{
		"// ... existing code ...":               true,
		"    # rest of the file unchanged":       true,
		"/* other methods unchanged */":          true,
		"// previous code remains the same":      true,
		"// ... more code here":                  true,
		"// ... (existing code) ...":             true,
		"<!-- ... -->":                           false,
		"...":                                    false,
		"// Rest of the line is the value.":      false,
		"x = other(...)":                         false,
		"# Existing users keep their setting.":   false,
		"existing.push(...newItems);":            false,
		"others = [...others, item]":             false,
		"remaining = ...":                        false,
		"// Otherwise the value stays the same.": false,
		"{...state}":                             false,
	} {
		if IsStandIn(line) != expected {
			t.Errorf("%q: %v", line, !expected)
		}
	}
}

func TestStandInKeepsKnownLines(t *testing.T) {
	text := "a\n  // ... existing code ...\nb"

	if number, line, isFound := StandIn(text, nil); !isFound || number != 2 || line != "// ... existing code ..." {
		t.Errorf("%d %q %v", number, line, isFound)
	}

	if _, _, isFound := StandIn(text, func(string) bool { return true }); isFound {
		t.Error("a line the file has was refused")
	}
}

func TestWithoutLineNumbers(t *testing.T) {
	for text, expected := range map[string]string{
		"1\ta\n2\t\tb\n": "a\n\tb\n",
		" 9\ta\n\n10\tb": "a\n\nb",
		"1\ta\nb":        "",
		"plain":          "",
		"\n":             "",
	} {
		result, isChanged := WithoutLineNumbers(text)

		if isChanged != (expected != "") || isChanged && result != expected || !isChanged && result != text {
			t.Errorf("%q: %q, %v", text, result, isChanged)
		}
	}
}
