package tools

import (
	"context"
	"testing"
)

type wordArguments struct {
	SearchText string   `json:"search_text" help:"What to look for"`
	Folders    []string `json:"folders,omitempty" kind:"path" subject:"true" help:"Where to look"`
	Count      int      `json:"count,omitempty" default:"400" help:"How many"`
	Paging
}

// The pages of each kind of result have to pass the kit's own checks.
func TestCheck(t *testing.T) {
	Check(t, &Runner{Commands: NewSet(
		New(Definition[noArguments]{
			Name: "look", Description: "Look at the plan", Effect: Reads, Local: true,
			Run: func(ctx context.Context, _ noArguments) (Result, error) {
				Saw(ctx, "plan", "v1")
				return Result{Text: "The plan."}, nil
			},
		}),
		New(Definition[noArguments]{
			Name: "follow", Description: "Follow the plan", Effect: Reads, Local: true,
			Check: func(ctx context.Context, _ noArguments) error {
				if _, isSeen, _ := Seen(ctx, "plan"); !isSeen {
					return &Problem{What: "the plan was not looked at", Next: "Look at it first"}
				}

				return nil
			},
			Run: done[noArguments],
		}),
		New(Definition[wordArguments]{
			Name: "search", Description: "Search in files", Effect: Reads, Local: true,
			Run: func(_ context.Context, arguments wordArguments) (Result, error) {
				return Result{
					Warnings: []string{"one file could not be read"},
					Blocks:   []Block{{Kind: TextBlock, Source: "files", Text: numbered(arguments.Count)}},
				}, nil
			},
		}),
		New(Definition[nameArguments]{
			Name: "build", Description: "Build a program", Effect: Changes, Local: true,
			Run: func(context.Context, nameArguments) (Result, error) {
				return Result{Text: "Built.", Blocks: []Block{{Kind: OutputBlock, Text: numbered(900)}}}, nil
			},
		}),
	)},
		Sample{Command: "search", Arguments: `{"search_text":"x","folders":["a"],"count":300}`},
		Sample{Command: "search", Arguments: `{"search_text":"x","count":1}`},
		Sample{Command: "look", Arguments: `{}`},
		Sample{Command: "follow", Arguments: `{}`, After: []Sample{{Command: "look"}}},
		Sample{Command: "build", Arguments: `{"name":"main.go"}`},
	)
}
