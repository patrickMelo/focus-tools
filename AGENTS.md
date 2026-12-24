# Focus Tools

A Go library for building tools that small local models use. A command is defined once and runs over MCP, in a terminal, or inside an agent.

`README.md` shows what it does and how a call runs.

## Commands

Run them from the project root.

- Format: `gofmt -w .`
- Vet: `go vet ./...`
- Test: `go test ./...`
- Accept changed `.golden` files: `UPDATE_GOLDEN=1 go test ./package`. Read the difference before you do.
- Fuzz arguments: `go test ./package -run '^$' -fuzz '^FuzzPrepare$' -fuzztime 20s -fuzzminimizetime 1x`
- Fuzz pages: `go test ./package -run '^$' -fuzz '^FuzzPages$' -fuzztime 20s -fuzzminimizetime 1x`
- Fuzz replacing: `go test ./package -run '^$' -fuzz '^FuzzReplace$' -fuzztime 20s -fuzzminimizetime 1x`

## Before you say a change is done

1. Run format, vet and test. Fix what they report.
2. If you changed `arguments.go` or `parameters.go`, fuzz arguments. If you changed `result.go`, `render.go` or `runner.go`, fuzz pages. If you changed `replace.go`, fuzz replacing. If it fails, fix the code and keep the file it saved in `package/testdata/fuzz/`.
3. Add a test for new behavior. Do not change an expected value only to make a test pass.

## Rules

- **Ask first** before you add a feature or change behavior.
- **Not planned:** MCP over HTTP, and MCP's resources, prompts, roots, sampling and logging.
- **Standard library only.** Add no dependencies.
- **Keep it general.** Nothing here is specific to one project that uses it.
- **One folder, few files.** Add to an existing file. About 500 lines per file is fine. Do not add packages.
- **Commit or push only when the user asks.**

## Where things are

One package, `tools`, in `package/`. Import it as `github.com/patrickMelo/focus-tools/package`.

Commands:

- `command.go`: `Definition`, `New`, `Set`, `Call`, subjects, token costs, "did you mean".
- `parameters.go`: reads the struct tags and writes the JSON schema.
- `arguments.go`: checks and repairs what the model sent. `StandIn` and `WithoutLineNumbers` find mistakes in long texts.
- `result.go`: `Result`, `Outcome`, `Block`, `Fact`, tables, `Problem`, and `Reader`, which writes a problem as text.
- `render.go`: writes a result as text and picks the page to show. `Paging`, `Cut`.
- `runner.go`: `Runner` with `Prepare`, `Check` and `Run`, `Caller`, `Output`, `Display`, `Span` (what the model was shown), time limits, `Progress`, `Confirm`, `read_rest`, and the switch for each help.
- `conversation.go`: `Conversation` remembers repeated calls, saved results, and what the model saw. `Changed` is for changes outside the runner.

Ways to use them:

- `mcp.go`: `Server`, messages, protocol versions, the tool list.
- `mcp_calls.go`: running calls, cancellation, progress, asking the user.
- `terminal.go`: `App` and `Main`: flags, help, `-json`, and `<program> mcp`.

Helpers for writing commands:

- `folders.go`: `Folders` limits a command to some folders: `Find`, `FindEntry`, `Read`, `Write`, `Walk`, `Problem`.
- `program.go`: `Program` runs another program: `Run`, `Start`, then `Stop` or `Kill`. Linux only.
- `keep.go`: `Cache`, and `OnDemand` for slow resources.
- `replace.go`: `Replace` finds quoted text that is almost right.

Tests:

- `testkit.go`: for the tests of other projects too. `Check` for all commands of a program, `TestClient` for MCP in memory, `Golden`.
- `command_test.go`: definitions and arguments. `runner_test.go`: results and the runner. `helpers_test.go`: folders, replacing, the cache and `OnDemand`. The others are named after what they test.

## Define a command

```go
type readArguments struct {
	Path   string `json:"path" kind:"path" subject:"true" position:"1" help:"For example: source/main.go"`
	Offset int    `json:"offset,omitempty" min:"1" help:"First line to show"`
}

var read = tools.New(tools.Definition[readArguments]{
	Name:        "read",
	Description: "Read a file",
	Effect:      tools.Reads,
	Local:       true,
	Run: func(ctx context.Context, arguments readArguments) (tools.Result, error) {
		return tools.Result{Text: "..."}, nil
	},
})
```

- An argument is required unless it has `omitempty` or `default`.
- `position` is its place on the command line. Without it, it is a flag there.
- `Effect` is `Reads`, `Changes` or `Destroys`. Only a terminal asks before `Destroys` by itself. When the user must agree everywhere, call `tools.Confirm` in `Run` and set `Confirms`, so that a terminal does not ask twice.
- All tags are explained above `New` in `command.go`.
- Embed `tools.Paging` in the arguments when a command that reads can give a long result. Return all of it: the runner picks the page.
- Put content from a file, page or program in a `Block`. Set `Source` when others wrote it.
- Return `Outcome: tools.Failed` when a program failed. Return an error when there is no result.
- When the context ends, return what you have and the context's error.

## Use the helpers

```go
folders, err := tools.OpenFolders([]string{"."}, ".git", "*.pem") // once, when the program starts

// In a command's Run:
data, place, err := folders.Read(arguments.Path, 1<<20)
replaced, err := tools.Replace(string(data), arguments.Old, arguments.New)
place, err = folders.Write(arguments.Path, []byte(replaced.Text))
```

- Never open the path the model gave. Use `folders.Read` and `folders.Write`, or `place.Root` with `place.Name`.
- `Find` is for reading and writing. `FindEntry` is for moving and deleting. Set `folders.NoLinks` to refuse every path through a link.
- Give an error from `place.Root` to `folders.Problem`, which says what to do next.
- Put what `Walk` returns in the result's `NotCovered`.
- Show `Replacement.Block()` and `Note` in the result.
- Run a program with `tools.Program{...}.Run(ctx)`, then return `ended.Result(), err`.

## Make a program

```go
func main() {
	runner := &tools.Runner{Commands: tools.NewSet(read)}
	os.Exit(tools.Main(tools.App{Name: "files", Version: "1.0", Runner: runner}))
}
```

`files read main.go` runs the command. `files mcp` starts the MCP server.

Test it with one call that works for each command. A command that changes something is really run. When a call needs others before it, such as reading a file before editing it, put those in the sample's `After`:

```go
func TestCommands(t *testing.T) {
	runner := &tools.Runner{Commands: tools.NewSet(read)}
	tools.Check(t, runner, tools.Sample{Command: "read", Arguments: `{"path":"main.go"}`})
}
```

## Keep these true

- An error for the model is a `*Problem`: `What` is wrong, and `Next` or `Steps` says what to do.
- Name another command in a `Step`, never in plain text. The model may know it by another name.
- Repair an argument only when it can mean one thing. Otherwise refuse it and suggest.
- Never change the text of an argument without `kind`, such as file content or a search pattern.
- `Describe`, `Subjects` and `Check` change nothing. They run before the user approves.
- Preparing `call.Arguments` again gives the same call.
- The schema is short and its order never changes.
- The text never passes the caller's limit, which is at least 2000 bytes, and the pages together show every line.
- A change never runs again to show the rest of its result.
- What could not be read is `Unknown`, never "no".
- Content never starts a line with `[note`: only the runner does.
- Only MCP messages go to standard output while the MCP server runs.
- An MCP connection is not a conversation. Only versions with a handshake are treated as one.
- The answer to a confirmation counts once, and only for the call that asked.

## Code style

- Use descriptive names: no `a`, `b` or `x`.
- Put an empty line between blocks of logic.
- Comments say why, not what.
- Use plain, short words in messages.
