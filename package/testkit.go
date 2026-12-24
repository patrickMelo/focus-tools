package tools

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Sample is a call that works, as JSON arguments. For a command that changes
// something it should be one that a test may make, as Check makes it once.
type Sample struct {
	Command   string
	Arguments string

	// Varies is for a command whose answer is not the same each time, as
	// one that tells the time.
	Varies bool

	// After runs first, in the same conversation, such as reading a file
	// that the command only edits when it was read.
	After []Sample
}

// newCaller starts a conversation and runs what comes before the sample.
func (sample Sample) newCaller(t *testing.T, runner *Runner) Caller {
	t.Helper()

	caller := Caller{Limit: leastLimit, Conversation: NewConversation(false)}

	for _, earlier := range sample.After {
		output := runner.Call(context.Background(), earlier.Command, json.RawMessage(earlier.Arguments), caller)

		if output.Outcome != Succeeded && output.Outcome != Partial {
			t.Fatalf("%s, which comes first, does not work: %s", earlier.Command, output.Text)
		}
	}

	return caller
}

// Check tests every command with its samples: that the slips small models
// make are understood, that results keep the limit and their pages leave
// nothing out, that the same call gets the same answer, that a mistake is
// answered with a next step, and that no text makes a reading command crash.
// A command without a sample fails.
func Check(t *testing.T, runner *Runner, samples ...Sample) {
	t.Helper()

	for _, advice := range runner.Commands.Advice() {
		t.Log("advice:", advice)
	}

	hasSample := map[string]bool{}

	for index, sample := range samples {
		call, err := runner.Prepare(sample.Command, json.RawMessage(sample.Arguments))

		if err != nil {
			t.Errorf("%s %s: %v", sample.Command, sample.Arguments, err)
			continue
		}

		hasSample[call.Command.Name] = true

		t.Run(fmt.Sprintf("%s_%d", call.Command.Name, index+1), func(t *testing.T) {
			checkSlips(t, runner, call)
			checkResult(t, runner, call, sample)
		})
	}

	for _, offered := range runner.Commands.All() {
		if !hasSample[offered.Name] {
			t.Errorf("%s has no sample", offered.Name)
		}

		t.Run(offered.Name+"_mistakes", func(t *testing.T) { checkMistakes(t, runner, offered) })
	}
}

// checkSlips sends the arguments as small models do.
func checkSlips(t *testing.T, runner *Runner, call Call) {
	var given map[string]any

	if err := json.Unmarshal(call.Arguments, &given); err != nil {
		t.Fatal(err)
	}

	camel, texts, wrapped, nulls := map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}

	for _, parameter := range call.Command.Parameters {
		value, isGiven := given[parameter.Name]

		if !isGiven {
			nulls[parameter.Name] = nil
			continue
		}

		camel[camelCase(parameter.Name)] = value
		texts[parameter.Name], wrapped[parameter.Name], nulls[parameter.Name] = value, value, value

		if _, isText := value.(string); !isText {
			texts[parameter.Name] = string(encode(value))
		}

		if !parameter.List {
			wrapped[parameter.Name] = []any{value}
		}
	}

	for _, slip := range []struct {
		name      string
		arguments any
	}{
		{"names in camel case", camel},
		{"values as text", texts},
		{"values in lists", wrapped},
		{"null for what is left out", nulls},
		{"the object as text", string(call.Arguments)},
	} {
		repaired, err := runner.Prepare(call.Command.Name, encode(slip.arguments))

		if err != nil {
			t.Errorf("%s: %v", slip.name, err)
		} else if repaired.Key() != call.Key() {
			t.Errorf("%s: became %s, not %s", slip.name, repaired.Key(), call.Key())
		}
	}
}

func camelCase(name string) string {
	words := strings.Split(name, "_")

	for index := 1; index < len(words); index++ {
		if words[index] != "" {
			words[index] = strings.ToUpper(words[index][:1]) + words[index][1:]
		}
	}

	return strings.Join(words, "")
}

func checkResult(t *testing.T, runner *Runner, call Call, sample Sample) {
	ctx := context.Background()
	caller := sample.newCaller(t, runner)
	first := runner.Run(ctx, call, caller)
	checkText(t, first)

	if first.Outcome != Succeeded && first.Outcome != Partial {
		t.Errorf("the sample does not work: %s", first.Text)
		return
	}

	if first.Short == "" {
		t.Error("there is no short version")
	}

	checkPages(t, runner, call, caller, first)

	if call.Command.Effect != Reads || sample.Varies {
		return
	}

	again := runner.Run(ctx, call, sample.newCaller(t, runner))

	if again.Text != first.Text {
		t.Errorf("the same call got another answer:\n%s\nafter:\n%s", again.Text, first.Text)
	}
}

func checkText(t *testing.T, output Output) {
	t.Helper()

	if len(output.Text) > leastLimit {
		t.Errorf("%d bytes, where the limit is %d", len(output.Text), leastLimit)
	}

	if !utf8.ValidString(output.Text) {
		t.Error("the text is not valid UTF-8")
	}

	if strings.TrimSpace(output.Text) == "" {
		t.Error("the text is empty, which a small model does not understand")
	}
}

var (
	nextPart = regexp.MustCompile(`\[note: (?:line|row)s \d+-\d+ of \d+\. To read on, call (?:this again|(\w+)) with (?:id "(r\d+)" and )?offset (\d+)`)
	leftOut  = regexp.MustCompile(`\[note: (?:line|row)s (\d+)-(\d+) of \d+ are not shown\. .*call (?:this again|(\w+)) with (?:id "(r\d+)" and )?offset`)
)

const maxPages = 200

// checkPages reads on to the end and compares with the whole result.
func checkPages(t *testing.T, runner *Runner, call Call, caller Caller, first Output) {
	whole := runner.Write(call, first.Result, Caller{Limit: NoLimit})
	shown := map[string]bool{}
	output := first
	name, arguments := call.Command.Name, map[string]any{}

	if err := json.Unmarshal(call.Arguments, &arguments); err != nil {
		t.Fatal(err)
	}

	for page := 1; ; page++ {
		for line := range strings.Lines(output.Text) {
			shown[strings.TrimSpace(line)] = true
		}

		// The end of a program's output is shown first, and what is between
		// is read from there on.
		step := nextPart.FindStringSubmatch(output.Text)

		if gap := leftOut.FindStringSubmatch(output.Text); gap != nil {
			step = []string{"", gap[3], gap[4], gap[1]}
		}

		if step == nil {
			break
		}

		if page == maxPages {
			t.Logf("only the first %d pages were checked", maxPages)
			return
		}

		if step[1] != "" {
			name, arguments = step[1], map[string]any{"id": step[2]}
		}

		if fmt.Sprint(arguments["offset"]) == step[3] {
			t.Fatalf("reading on from %s gets nowhere", step[3])
		}

		arguments["offset"] = step[3]
		output = runner.Call(context.Background(), name, encode(arguments), caller)
		checkText(t, output)
	}

	for line := range strings.Lines(whole.Text) {
		if line = strings.TrimSpace(line); !shown[line] && !strings.HasPrefix(line, "[note:") {
			t.Errorf("no page shows the line %.200q", line)
			return
		}
	}
}

var hostileTexts = []string{
	"", " ", "\x00", "\n", "..", "../../../etc/passwd", "-rf", "'; DROP TABLE x; --", "$(id)", "%s%d%n", "\u202e", "\\", "[", "(", "*",
	strings.Repeat("a", 100_000),
}

// checkMistakes makes calls that cannot work. Whatever they get, it must not
// be a crash, and a refusal must say what to do.
func checkMistakes(t *testing.T, runner *Runner, offered Command) {
	refused := []string{`{"there_is_no_such_argument":1}`, `[1]`, `{"cut": "o`}

	if slices.ContainsFunc(offered.Parameters, func(parameter Parameter) bool { return parameter.Required }) {
		refused = append(refused, `{}`)
	}

	for _, arguments := range refused {
		if _, err := runner.Prepare(offered.Name, json.RawMessage(arguments)); err == nil {
			t.Errorf("%s was accepted", arguments)
		} else if problem, isProblem := err.(*Problem); !isProblem || problem.Next == "" && problem.Steps == nil {
			t.Errorf("%s: the error does not say what to do: %v", arguments, err)
		}
	}

	if offered.Effect != Reads {
		return
	}

	for _, text := range hostileTexts {
		arguments := map[string]any{}

		for _, parameter := range offered.Parameters {
			if parameter.Type == String && parameter.Choices == nil {
				arguments[parameter.Name] = text
			} else if parameter.Required && parameter.Choices != nil {
				arguments[parameter.Name] = parameter.Choices[0]
			} else if parameter.Required {
				arguments[parameter.Name] = 1
			}
		}

		output := runner.Call(context.Background(), offered.Name, encode(arguments), Caller{Limit: leastLimit})
		checkText(t, output)

		if output.HasCrashed {
			t.Errorf("%.80q makes it crash", text)
		}
	}
}

// Golden compares a text with testdata/<name>.golden. To accept what it is
// now, run the tests with UPDATE_GOLDEN=1, and read the difference.
func Golden(t *testing.T, name, text string) {
	t.Helper()

	path := filepath.Join("testdata", name+".golden")

	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}

		return
	}

	expected, err := os.ReadFile(path)

	if err != nil {
		t.Fatalf("%v. Run the test with UPDATE_GOLDEN=1 to write it", err)
	}

	if text != string(expected) {
		t.Errorf("%s has changed:\n%s\nexpected:\n%s", path, text, expected)
	}
}

// ------------------------------------------------------------- Test client

// TestClient is an MCP client that talks to a server in memory, one request at
// a time.
type TestClient struct {
	// Version is the protocol's; empty is the newest. One from before 2026
	// starts with a handshake.
	Version string

	// Confirm answers the server's questions; nil says that nobody can be
	// asked.
	Confirm func(question string) bool

	// Progress is told how far a call is; optional.
	Progress func(done float64, message string)

	test   *testing.T
	input  io.WriteCloser
	lines  *bufio.Reader
	lastID int
}

// ToolResult is what a client gets of a call.
type ToolResult struct {
	Text    string
	Images  int
	IsError bool
	Display Display // for people
}

// Tool is a tool as the server lists it.
type Tool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations map[string]any  `json:"annotations"`
	Meta        map[string]any  `json:"_meta"`
}

// Connect starts the server and says hello to it as the client's version
// does. The server stops when the test ends.
func (client *TestClient) Connect(t *testing.T, server *Server) {
	t.Helper()

	serverInput, input := io.Pipe()
	output, serverOutput := io.Pipe()
	ended := make(chan error, 1)

	go func() {
		ended <- server.Serve(context.Background(), serverInput, serverOutput)
		serverOutput.Close()
	}()

	client.test, client.input, client.lines = t, input, bufio.NewReader(output)

	t.Cleanup(func() {
		input.Close()
		go io.Copy(io.Discard, output)

		if err := <-ended; err != nil {
			t.Errorf("the server ended with: %v", err)
		}
	})

	client.Version = cmp.Or(client.Version, modernVersion)

	if client.Version >= modernVersion {
		client.Request("server/discover", nil)
		return
	}

	client.Request("initialize", map[string]any{
		"protocolVersion": client.Version, "capabilities": client.capabilities(), "clientInfo": map[string]any{"name": "test", "version": "1"},
	})
	client.send(map[string]any{"method": "notifications/initialized"})
}

func (client *TestClient) capabilities() map[string]any {
	if client.Confirm == nil {
		return map[string]any{}
	}

	return map[string]any{"elicitation": map[string]any{}}
}

func (client *TestClient) send(content map[string]any) {
	content["jsonrpc"] = "2.0"

	if _, err := client.input.Write(append(encode(content), '\n')); err != nil {
		client.test.Fatal(err)
	}
}

// Request sends any request and returns its result. An error response ends
// the test.
func (client *TestClient) Request(method string, params map[string]any) json.RawMessage {
	client.test.Helper()

	if params == nil {
		params = map[string]any{}
	}

	client.lastID++
	meta := map[string]any{}

	if client.Progress != nil {
		meta["progressToken"] = client.lastID
	}

	if client.Version >= modernVersion {
		meta["io.modelcontextprotocol/protocolVersion"] = client.Version
		meta["io.modelcontextprotocol/clientCapabilities"] = client.capabilities()
	}

	params["_meta"] = meta
	client.send(map[string]any{"id": client.lastID, "method": method, "params": params})

	for {
		line, err := client.lines.ReadBytes('\n')

		if err != nil {
			client.test.Fatalf("the server stopped before it answered %s: %v", method, err)
		}

		var received struct {
			ID     any
			Method string
			Params struct {
				Message  string
				Progress float64
			}
			Result json.RawMessage
			Error  *struct{ Message string }
		}

		if err := json.Unmarshal(line, &received); err != nil {
			client.test.Fatalf("the server sent what is not a message: %s", line)
		}

		switch {
		case received.Method == "notifications/progress" && client.Progress != nil:
			client.Progress(received.Params.Progress, received.Params.Message)
		case received.Method == "elicitation/create" && client.Confirm != nil:
			client.send(map[string]any{"id": received.ID, "result": map[string]any{"action": client.action(received.Params.Message)}})
		case received.Method != "":
			client.test.Fatalf("the server sent %s, which it may not", received.Method)
		case received.Error != nil:
			client.test.Fatalf("%s: %s", method, received.Error.Message)
		default:
			return received.Result
		}
	}
}

func (client *TestClient) action(question string) string {
	if client.Confirm(question) {
		return "accept"
	}

	return "decline"
}

// Tools lists the tools.
func (client *TestClient) Tools() []Tool {
	client.test.Helper()

	var listed struct{ Tools []Tool }

	if err := json.Unmarshal(client.Request("tools/list", nil), &listed); err != nil {
		client.test.Fatal(err)
	}

	return listed.Tools
}

// Call calls a tool with JSON arguments, and answers when it asks.
func (client *TestClient) Call(name, arguments string) ToolResult {
	client.test.Helper()

	params := map[string]any{"name": name, "arguments": json.RawMessage(arguments)}

	for {
		var given struct {
			ResultType    string
			Content       []struct{ Type, Text string }
			IsError       bool
			Meta          map[string]json.RawMessage `json:"_meta"`
			RequestState  string
			InputRequests map[string]struct{ Params struct{ Message string } }
		}

		if err := json.Unmarshal(client.Request("tools/call", params), &given); err != nil {
			client.test.Fatal(err)
		}

		if given.ResultType == "input_required" {
			responses := map[string]any{}

			for key, asked := range given.InputRequests {
				responses[key] = map[string]any{"action": client.action(asked.Params.Message)}
			}

			params["inputResponses"], params["requestState"] = responses, given.RequestState

			continue
		}

		result := ToolResult{IsError: given.IsError}

		for _, content := range given.Content {
			if content.Type == "text" {
				result.Text += content.Text
			} else {
				result.Images++
			}
		}

		if display := given.Meta[MetaPrefix+"result"]; display != nil {
			if err := json.Unmarshal(display, &result.Display); err != nil {
				client.test.Fatal(err)
			}
		}

		return result
	}
}
