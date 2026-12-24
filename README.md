# Focus Tools

A Go library for building tools that small local models can use well.

You write a command once, as a function that takes a struct. It then works in a
terminal, over MCP, and directly inside an agent.

Small models have little context. They misspell names, forget what they read and
repeat calls that did not help. The library deals with that, so that your
command does not have to:

- **Arguments** are checked, and clear slips are repaired.
- **Errors** say what to do next, with a "Did you mean" where one fits.
- **Long results** come in pages, 7 KB at a time unless you change it.
- **Repeated calls** get a note that says so, where it is known that they are of
  one conversation.
- **Text from outside**, such as a web page, is marked as not being instructions.

It needs Go 1.27 and nothing else.

## Does it help?

In a small trial with Qwen4 35B A3B, 20 tasks were run once each:

| | Right | Calls | Text read |
|---|---|---|---|
| With all of the help | 18 | 54 | 104 KB |
| Without it | 13 | 116 | 293 KB |

Without the help, the model could not reach the rest of a long result, which is
part of the difference. Marking outside text made none with this model. Smaller
models have not been tried yet.

## What it provides

**For commands**

- Arguments from a Go struct: types, defaults, ranges, choices, lists and other
  names for the same thing. The JSON schema and the flags come from it.
- What a call will do before it runs, and what it acts on, so that an agent can
  ask the user first.
- Results made of text, code, tables, diffs, program output, facts and images.
- Outcomes that tell "failed" from "not run" and from "it may have happened",
  as when a change ran out of time.
- Time limits, canceling, progress, and asking the user to confirm.

**For small models**

- Short schemas that never change their order.
- Paging, with `offset` and `find`. Reading on never runs a change again.
- What could not be read is "unknown", never "no", and a result says what was
  not looked at.

**For programs**

- An MCP server over standard input and output, for the 2026-07-28 version and
  older ones.
- A command line with flags, help and JSON output, which asks before a command
  that destroys something.

**For writing commands**

- Access limited to some folders, with a list of what stays closed.
- Running other programs, and stopping everything they started.
- A cache, and slow resources that start when needed and stop when idle.
- Replacing text that was quoted almost right.
- A test kit that tries your commands the way small models use them.

## How a call runs

```
 a model            a person           your agent
    |                  |                   |
    v                  v                   |
 MCP server         terminal               |
    |                  |                   |
    +------------------+-------------------+
                       |
                       v
     runner    check and repair the arguments
               notice repeated calls
                       |
                       v
     command   your function, with a time limit
                       |
                       v
     runner    write the result as text
               pick the page that fits
                       |
                       v
         text for the model, data for people
```

Everything goes through the runner, so a command gets all of the help without
code of its own. The five kinds of help listed at the top can each be switched
off with `Runner.Without`, to measure whether they do any good.

## Example

```go
package main

import (
	"context"
	"os"

	tools "github.com/patrickMelo/focus-tools/package"
)

type readArguments struct {
	Path string `json:"path" kind:"path" subject:"true" position:"1" help:"For example: docs/notes.txt"`
	tools.Paging
}

func main() {
	folders, err := tools.OpenFolders([]string{"."}, ".git", "*.pem")

	if err != nil {
		panic(err)
	}

	read := tools.New(tools.Definition[readArguments]{
		Name:        "read",
		Description: "Read a file",
		Effect:      tools.Reads,
		Local:       true,
		Run: func(ctx context.Context, arguments readArguments) (tools.Result, error) {
			data, _, err := folders.Read(arguments.Path, 1<<20)

			if err != nil {
				return tools.Result{}, err
			}

			return tools.Result{Blocks: []tools.Block{{Kind: tools.TextBlock, Text: string(data), FirstLine: 1}}}, nil
		},
	})

	runner := &tools.Runner{Commands: tools.NewSet(read)}
	os.Exit(tools.Main(tools.App{Name: "files", Version: "1.0", Runner: runner}))
}
```

In a terminal, once this is built as `files`:

```
$ files read notse.txt
Error: notse.txt does not exist. Did you mean notes.txt?
```

`files help read` explains the command. `files mcp` starts the MCP server, which
is what you give to an MCP client as the command to run. There, a model that
reads a long file gets the first page, and this:

```
[note: lines 1-560 of 900. To read on, call this again with offset 561 and the rest unchanged.]
```

`files mcp -limit 12000` allows pages of 12000 bytes.

## Where to look

Everything is in `package/`.

| Files | What they do |
|---|---|
| `command.go`, `parameters.go`, `arguments.go` | Define commands and check what is sent |
| `result.go`, `render.go` | Results, and how they are shown |
| `runner.go`, `conversation.go` | Run calls, and remember what was asked |
| `mcp.go`, `mcp_calls.go`, `terminal.go` | The MCP server and the command line |
| `folders.go` | Limit a command to some folders |
| `program.go` | Run other programs, on Linux only |
| `keep.go` | A cache, and slow resources that start when needed |
| `replace.go` | Replace text that a model quoted almost right |
| `testkit.go` | Test your own commands: `tools.Check` tries the slips models make |
