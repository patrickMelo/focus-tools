package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"weak"
)

type nameArguments struct {
	Name string `json:"name" kind:"path" subject:"true" help:"For example: main.go"`
}

type servedListArguments struct {
	Folder string `json:"folder,omitempty" default:"." kind:"path" subject:"true" help:"Where to look"`
	Count  int    `json:"count,omitempty" default:"600" help:"How many"`
	Paging
}

type servedShellArguments struct {
	Command string `json:"command" help:"For example: go test"`
}

// newServer has a command of each kind. started gets a word when a slow one
// begins and when it is stopped.
func newServer(started chan string) *Server {
	return &Server{Name: "sample", Version: "1.2", Instructions: "Look before you change.", Runner: &Runner{
		Log: log.New(io.Discard, "", 0),
		Commands: NewSet(
			New(Definition[servedListArguments]{
				Name: "list", Title: "List files", Description: "List files", Effect: Reads, Local: true,
				Run: func(_ context.Context, arguments servedListArguments) (Result, error) {
					table := Block{Kind: TableBlock, Columns: []string{"name", "bytes"}}

					for number := range arguments.Count {
						table.Rows = append(table.Rows, []string{fmt.Sprintf("file_%d.go", number+1), fmt.Sprint(number * 7)})
					}

					return Result{Blocks: []Block{table}}, nil
				},
			}),
			New(Definition[nameArguments]{
				Name: "create", Description: "Create a file", Effect: Changes, Local: true,
				Run: func(_ context.Context, arguments nameArguments) (Result, error) {
					return Result{Text: "Created " + arguments.Name + "."}, nil
				},
			}),
			New(Definition[nameArguments]{
				Name: "remove", Description: "Remove a file", Effect: Destroys, Local: true,
				Run: func(ctx context.Context, arguments nameArguments) (Result, error) {
					isAgreed, err := Confirm(ctx, "Remove "+arguments.Name+"?")

					if err != nil {
						return Result{Outcome: NotRun}, err
					}

					if !isAgreed {
						return Result{Outcome: NotRun, Text: "The user said no."}, nil
					}

					return Result{Text: "Removed " + arguments.Name + "."}, nil
				},
			}),
			New(Definition[servedShellArguments]{
				Name: "shell", Description: "Run a command", Effect: Destroys,
				Subjects: func(servedShellArguments) Subjects { return Subjects{Unknown: true} },
				Run: func(_ context.Context, arguments servedShellArguments) (Result, error) {
					output := strings.Repeat("a line of output\n", 2000) + "it failed\n"

					return Result{Outcome: Failed, Measure: "exit 1", Blocks: []Block{{Kind: OutputBlock, Text: output}}}, nil
				},
			}),
			New(Definition[noArguments]{
				Name: "wait", Description: "Wait to be stopped", Effect: Reads,
				Run: func(ctx context.Context, _ noArguments) (Result, error) {
					started <- "started"
					<-ctx.Done()
					started <- "stopped"

					return Result{}, ctx.Err()
				},
			}),
			New(Definition[noArguments]{
				Name: "draw", Description: "Draw a picture", Effect: Reads, Local: true,
				Run: func(ctx context.Context, _ noArguments) (Result, error) {
					Progress(ctx, 1, 2, "drawing")
					time.Sleep(110 * time.Millisecond) // more than the server waits between two
					Progress(ctx, 0.5, 2, "going back")

					return Result{Blocks: []Block{{Kind: ImageBlock, Type: "image/png", Data: []byte("png"), Text: "a dot"}}}, nil
				},
			}),
		),
	}}
}

var versions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2024-11-05"}

func TestTools(t *testing.T) {
	var first string

	for _, version := range versions {
		client := &TestClient{Version: version}
		client.Connect(t, newServer(nil))
		tools := client.Tools()
		listed, _ := json.MarshalIndent(tools, "", "  ")

		if first == "" {
			first = string(listed)
			Golden(t, "tools", first+"\n")
		} else if string(listed) != first {
			t.Errorf("%s lists other tools", version)
		}
	}
}

func TestCallsInEachVersion(t *testing.T) {
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			told := ""
			client := &TestClient{
				Version:  version,
				Confirm:  func(question string) bool { return strings.Contains(question, "old.go") },
				Progress: func(done float64, text string) { told += fmt.Sprint(done, " ", text) },
			}
			client.Connect(t, newServer(nil))

			if result := client.Call("create", `{"name":"new.go"}`); result.Text != "Created new.go." || result.IsError || result.Display.Outcome != Succeeded {
				t.Errorf("%+v", result)
			}

			if result := client.Call("lst", `{}`); !result.IsError || !strings.Contains(result.Text, "Did you mean list?") {
				t.Errorf("%+v", result)
			}

			if result := client.Call("draw", `{}`); result.Images != 1 || told != "1 drawing" || len(result.Display.Blocks) != 1 || result.Display.Blocks[0].Data != nil {
				t.Errorf("%+v, told %q", result, told)
			}

			removed, kept := "Removed old.go.", "The user said no."

			if version == "2024-11-05" {
				removed, kept = "cannot be asked from here", "cannot be asked from here"
			}

			if result := client.Call("remove", `{"name":"old.go"}`); !strings.Contains(result.Text, removed) {
				t.Errorf("%+v", result)
			}

			if result := client.Call("remove", `{"name":"main.go"}`); !strings.Contains(result.Text, kept) || !result.IsError {
				t.Errorf("%+v", result)
			}

			// What is too large for people is cut, not left out.
			if result := client.Call("list", `{"count":12000}`); !result.Display.IsCut || len(result.Display.Blocks[0].Rows) < 1000 {
				t.Errorf("%d blocks for people", len(result.Display.Blocks))
			}

			result := client.Call("shell", `{"command":"go test"}`)

			if !result.IsError || result.Display.Measure != "exit 1" || !strings.Contains(result.Text, `call read_rest with id "r`) || !strings.Contains(result.Text, "it failed") {
				t.Errorf("%+v", result)
			}

			_, id, _ := strings.Cut(result.Text, "call read_rest with id ")
			id, _, _ = strings.Cut(id, " ")

			if rest := client.Call("read_rest", `{"id":`+id+`,"find":"it failed"}`); !strings.Contains(rest.Text, "is on line 2001") {
				t.Errorf("the rest cannot be read: %+v", rest)
			}
		})
	}
}

func TestNobodyToAsk(t *testing.T) {
	client := &TestClient{}
	client.Connect(t, newServer(nil))

	if result := client.Call("remove", `{"name":"old.go"}`); !strings.Contains(result.Text, "cannot be asked from here") {
		t.Errorf("%+v", result)
	}
}

// Without a handshake the server cannot tell conversations apart, so what
// one repeats is not held against another.
func TestRepeatNotesNeedAHandshake(t *testing.T) {
	for version, isNoted := range map[string]bool{"2026-07-28": false, "2025-06-18": true} {
		client := &TestClient{Version: version}
		client.Connect(t, newServer(nil))

		var result ToolResult

		for range 3 {
			result = client.Call("list", `{"count":1}`)
		}

		if strings.Contains(result.Text, "already answered") != isNoted {
			t.Errorf("%s: %s", version, result.Text)
		}
	}
}

// raw talks to a server in lines.
type raw struct {
	*testing.T
	input io.WriteCloser
	lines *bufio.Scanner
	ended chan error
}

func connect(t *testing.T, server *Server) raw {
	serverInput, input := io.Pipe()
	output, serverOutput := io.Pipe()
	client := raw{T: t, input: input, lines: bufio.NewScanner(output), ended: make(chan error, 1)}
	client.lines.Buffer(nil, 32<<20)

	go func() {
		client.ended <- server.Serve(context.Background(), serverInput, serverOutput)
		serverOutput.Close()
	}()

	t.Cleanup(func() { input.Close() })

	return client
}

func (client raw) send(line string) { io.WriteString(client.input, line+"\n") }

func (client raw) expect(parts ...string) string {
	client.Helper()

	if !client.lines.Scan() {
		client.Fatalf("the server stopped, where %q was expected", parts)
	}

	for _, part := range parts {
		if !strings.Contains(client.lines.Text(), part) {
			client.Errorf("%q is missing in %.600s", part, client.lines.Text())
		}
	}

	return client.lines.Text()
}

const (
	hello  = `{"jsonrpc":"2.0","id":"hello","method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}`
	modern = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"elicitation":{}}}`
)

func TestWrongMessages(t *testing.T) {
	client := connect(t, newServer(nil))

	for _, test := range []struct {
		line     string
		expected []string
	}{
		{`{"jsonrpc":`, []string{`"code":-32700`, `"id":null`}},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, []string{`"code":-32600`}},
		{strings.Repeat("x", 17<<20), []string{`"code":-32700`, "larger than 16 MiB"}},
		{`{"jsonrpc":"2.0","id":2}`, []string{`"code":-32600`, `"id":2`}},
		{`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, []string{`"code":-32602`, "protocolVersion"}},
		{`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"1900-01-01"}}}`, []string{`"code":-32022`, `"supported":["2026-07-28"]`, `"requested":"1900-01-01"`}},
		{`{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`, []string{`"code":-32602`, "clientCapabilities"}},
		{`{"jsonrpc":"2.0","id":6,"method":"resources/list","params":{` + modern + `}}`, []string{`"code":-32601`}},
		{`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":"x"}`, []string{`"code":-32602`}},
		{`{"jsonrpc":"2.0","id":8,"method":"ping"}`, []string{`"id":8`, `"result":{}`}},
		{`{"jsonrpc":"2.0","id":9,"method":"server/discover","params":{` + modern + `}}`, []string{`"resultType":"complete"`, `"supportedVersions":["2026-07-28"]`, `"ttlMs":`, `"cacheScope":"private"`, "Look before", "serverInfo"}},
		{`{"jsonrpc":"2.0","id":10,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, []string{`"protocolVersion":"2024-11-05"`, `"name":"sample"`}},
		{`{"jsonrpc":"2.0","id":11,"method":"initialize","params":{"protocolVersion":"2099-01-01"}}`, []string{`"protocolVersion":"2025-11-25"`}},
	} {
		// None of these gets an answer.
		client.send("")
		client.send(`{"jsonrpc":"2.0","method":"notifications/unknown"}`)
		client.send(`{"jsonrpc":"2.0","id":"nobody","result":{}}`)
		client.send(`{"jsonrpc":"2.0","id":"nobody","error":{"code":1,"message":"too late"}}`)
		client.send(test.line)
		client.expect(test.expected...)
	}
}

func TestCancel(t *testing.T) {
	started := make(chan string, 2)
	client := connect(t, newServer(started))
	client.send(hello)
	client.expect("2025-06-18")
	client.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"wait"}}`)
	<-started

	client.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"wait"}}`)
	client.expect(`"id":7`, "still running")

	// Other calls go on meanwhile.
	client.send(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"create","arguments":{"name":"a"}}}`)
	client.expect(`"id":8`, "Created a.")

	client.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`)

	if word := <-started; word != "stopped" {
		t.Error(word)
	}

	// The cancelled one gets no answer, so the next line is of the ping.
	client.send(`{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	client.expect(`"id":9`)
}

func TestServerStopsWithItsInput(t *testing.T) {
	started := make(chan string, 2)
	client := connect(t, newServer(started))
	client.send(hello)
	client.expect("2025-06-18")
	client.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait"}}`)
	<-started
	client.input.Close()

	go func() {
		for client.lines.Scan() {
		}
	}()

	select {
	case err := <-client.ended:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server goes on")
	}
}

// Neither input that stays open nor a client that does not read keeps the
// server, and what is sent later starts nothing.
func TestServerStopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan string, 2)
		serverInput, input := io.Pipe()
		output, serverOutput := io.Pipe()
		ctx, stop := context.WithCancel(t.Context())
		ended := make(chan error, 1)

		go func() { ended <- newServer(started).Serve(ctx, serverInput, serverOutput) }()

		call := `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"%s",` + modern + "}}\n"
		fmt.Fprintf(input, call, 1, "wait")
		<-started
		fmt.Fprintf(input, call, 2, "lst")
		synctest.Wait() // its answer waits to be read
		stop()

		if word := <-started; word != "stopped" {
			t.Error(word)
		}

		if err := <-ended; err == nil {
			t.Error("the answer that was not read is not an error")
		}

		output.Close()
		fmt.Fprintf(input, call, 3, "wait")
		input.Close()
		synctest.Wait()

		if len(started) > 0 {
			t.Error("a call started after the server ended")
		}
	})
}

// A question that was answered must not keep the server and its saved
// results in memory for as long as it could have waited.
func TestAnsweredQuestionsAreForgotten(t *testing.T) {
	server := newServer(nil)
	held := weak.Make(server)

	t.Run("session", func(t *testing.T) {
		client := &TestClient{Confirm: func(string) bool { return true }}
		client.Connect(t, server)
		client.Call("remove", `{"name":"old.go"}`)
	})

	server = nil

	for range 50 {
		if runtime.GC(); held.Value() == nil {
			return
		}

		time.Sleep(50 * time.Millisecond) // it may still be ending
	}

	t.Error("the server is still in memory")
}

// The answer to a question must count once, and for its own call only.
func TestAnswersCannotBeReused(t *testing.T) {
	client := connect(t, newServer(nil))
	lastID := 0

	remove := func(name, more string) string {
		lastID++
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"remove","arguments":{ "name": %q },%s%s}}`, lastID, name, modern, more)
	}

	ask := func() string {
		client.send(remove("old.go", ""))

		var asked struct{ Result struct{ RequestState string } }

		if err := json.Unmarshal([]byte(client.expect(`"resultType":"input_required"`, "Remove old.go?")), &asked); err != nil {
			t.Fatal(err)
		}

		return asked.Result.RequestState
	}

	yes := func(state string) string {
		return fmt.Sprintf(`,"requestState":%q,"inputResponses":{"confirm":{"action":"accept"}}`, state)
	}

	state := ask()
	client.send(remove("main.go", yes(state)))
	client.expect("no longer open", `"isError":true`)

	state = ask()
	client.send(remove("old.go", yes(state)))
	client.expect("Removed old.go.")
	client.send(remove("old.go", yes(state)))
	client.expect("no longer open")
	client.send(remove("old.go", yes("made-up")))
	client.expect("no longer open")

	// One without the answer is asked again.
	client.send(remove("old.go", fmt.Sprintf(`,"requestState":%q`, ask())))
	client.expect("input_required", "Remove old.go?")
}

// A client may ask again and again without an answer.
func TestCallsAtOnceHaveALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan string, 100)
		client := connect(t, newServer(started))

		// What waits for the user must not take the place of others.
		for number := range maxCallsAtOnce {
			client.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":"ask %d","method":"tools/call","params":{"name":"remove","arguments":{"name":"a"},%s}}`, number, modern))
			client.expect("input_required")
		}

		for number := range maxCallsAtOnce + 2 {
			client.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"wait","arguments":{},%s}}`, number, modern))
			synctest.Wait()
		}

		if len(started) != maxCallsAtOnce {
			t.Errorf("%d run at once", len(started))
		}

		// The first ends and the next begins, but not one that was canceled
		// while it waited.
		for _, number := range []int{maxCallsAtOnce, 0} {
			client.send(fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d}}`, number))
			synctest.Wait()
		}

		if len(started) != maxCallsAtOnce+2 { // one stopped, one started
			t.Errorf("%d words after one was stopped", len(started))
		}

		client.input.Close()

		// The server may still answer the calls it stops.
		for client.lines.Scan() {
		}

		if err := <-client.ended; err != nil {
			t.Error(err)
		}

		synctest.Wait()
	})
}

func TestUnansweredQuestions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := connect(t, newServer(nil))
		running := 0

		remove := func(id int, more, expected string) string {
			client.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"remove","arguments":{"name":"a"},%s%s}}`, id, modern, more))

			var asked struct{ Result struct{ RequestState string } }
			json.Unmarshal([]byte(client.expect(expected)), &asked)
			synctest.Wait()

			return fmt.Sprintf(`,"requestState":%q`, asked.Result.RequestState)
		}

		state := remove(0, "", "input_required")

		for number := range 5 {
			if number == 1 {
				running = runtime.NumGoroutine()
			}

			state = remove(number+1, state, "input_required")
		}

		if left := runtime.NumGoroutine() - running; left > 0 {
			t.Errorf("%d are left waiting", left)
		}

		time.Sleep(questionTimeout + time.Second)
		remove(9, state+`,"inputResponses":{"confirm":{"action":"accept"}}`, "no longer open")
	})
}

// A command may divide by a size that is 0.
func TestProgressThatIsNoNumber(t *testing.T) {
	count := New(Definition[noArguments]{Name: "count", Description: "Test", Effect: Reads, Run: func(ctx context.Context, _ noArguments) (Result, error) {
		Progress(ctx, math.NaN(), 1, "")
		Progress(ctx, 1, math.Inf(1), "")

		return Result{Text: "counted"}, nil
	}})
	client := &TestClient{Progress: func(float64, string) { t.Error("this cannot be told") }}
	client.Connect(t, &Server{Name: "sample", Runner: newRunner(count)})

	if result := client.Call("count", `{}`); result.Text != "counted" {
		t.Errorf("%+v", result)
	}
}
