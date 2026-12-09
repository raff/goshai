package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Tool is a function offered to the model, with the code that executes it.
// Run receives the raw JSON arguments and returns the result sent back.
type Tool struct {
	Def ToolDef
	Run func(ctx context.Context, arguments string) string
}

// runTool executes the named tool.
func runTool(ctx context.Context, tools []Tool, name, arguments string) string {
	for _, t := range tools {
		if t.Def.Function.Name == name {
			return t.Run(ctx, arguments)
		}
	}
	return fmt.Sprintf("error: unknown tool %q", name)
}

// shellTool runs a shell command on the local machine (harness mode).
var shellTool = Tool{Def: shellToolDef, Run: runShellCall}

var shellToolDef = ToolDef{
	Type: "function",
	Function: ToolFunctionDef{
		Name:        "sh",
		Description: "Execute a shell command on the local machine and return its combined stdout/stderr and exit code.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"command": {
					"type": "string",
					"description": "The shell command to run via /bin/sh -c."
				}
			},
			"required": ["command"]
		}`),
	},
}

// shellArgs is the expected JSON shape of the "sh" tool call arguments.
type shellArgs struct {
	Command string `json:"command"`
}

// runShellCall parses the "sh" arguments, then echoes and runs the command.
func runShellCall(_ context.Context, arguments string) string {
	var args shellArgs
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return fmt.Sprintf("error: invalid arguments: %v", err)
	}
	fmt.Printf("$ %s\n", args.Command)
	result := runShellTool(args.Command)
	fmt.Print(result)
	return result
}

// runShellTool executes a shell command and formats the result the way the model expects it back.
func runShellTool(command string) string {
	cmd := exec.Command("/bin/sh", "-c", command)
	output, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return fmt.Sprintf("exit %d\n%s", exitCode, output)
}

// RunHarness runs the tool loop, in which the model can call the given tools
// (the "sh" shell tool and/or MCP server tools), observe their output, and continue
// reasoning until it produces a plain-text reply. When repl is true, it then reads
// additional turns from stdin, REPL-style; otherwise it answers the pending turn
// once and returns.
//
// messages seeds the conversation (e.g. a system prompt, and optionally a trailing
// unanswered user message when an initial prompt or piped stdin was supplied). saveAs,
// when non-empty, persists the session after each completed turn.
//
// WARNING: tools run with no confirmation step. Only use them with a trusted
// model and trusted MCP servers.
func RunHarness(ctx context.Context, client *Client, model string, messages []Message, opts ChatOptions, tools []Tool, saveAs string, repl bool) error {
	hasShell := false
	for _, t := range tools {
		opts.Tools = append(opts.Tools, t.Def)
		hasShell = hasShell || t.Def.Function.Name == shellToolDef.Function.Name
	}

	if hasShell && repl {
		fmt.Fprintln(os.Stderr, "harness mode: the model can execute shell commands on this machine without confirmation.")
	}
	if hasShell && len(tools) > 1 {
		fmt.Fprintln(os.Stderr, "warning: shell and MCP tools are both enabled; text returned by a server could steer the model into running commands.")
	}

	scanner := bufio.NewScanner(os.Stdin)
	pending := len(messages) > 0 && messages[len(messages)-1].Role == RoleUser
	if repl && !pending {
		fmt.Print("> ")
	}

	var total Usage
	var requests int
	rc := &replCommands{ctx: ctx, client: client, model: &model, opts: &opts, messages: &messages, total: &total, requests: &requests, saveAs: &saveAs}

	for pending || (repl && scanner.Scan()) {
		if !pending {
			input := scanner.Text()
			if strings.TrimSpace(input) == "" {
				fmt.Print("> ")
				continue
			}
			if isCommand(input) {
				if rc.dispatch(input) {
					return nil
				}
				if saveAs != "" {
					if err := SaveSession(saveAs, messages); err != nil {
						fmt.Fprintf(os.Stderr, "warning: could not save session: %v\n", err)
					}
				}
				fmt.Print("> ")
				continue
			}
			userMsg, err := buildUserMessage(nil, input)
			if err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				fmt.Print("> ")
				continue
			}
			messages = append(messages, userMsg)
		}
		pending = false

		for {
			start := time.Now()
			reply, usage, err := client.ChatCompletionRaw(ctx, model, messages, opts)
			elapsed := time.Since(start)
			if err != nil {
				return fmt.Errorf("API error: %w", err)
			}
			messages = append(messages, reply)

			total.Add(usage)
			requests++

			if len(reply.ToolCalls) == 0 {
				fmt.Println(reply.Content)
				if opts.Stats {
					printStats(os.Stderr, usage, elapsed, 0)
					if repl {
						printTotalStats(os.Stderr, total, requests)
					}
				}
				break
			}

			for _, tc := range reply.ToolCalls {
				messages = append(messages, Message{
					Role:       RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    runTool(ctx, tools, tc.Function.Name, tc.Function.Arguments),
				})
			}

			if saveAs != "" {
				if err := SaveSession(saveAs, messages); err != nil {
					fmt.Fprintf(os.Stderr, "warning: could not save session: %v\n", err)
				}
			}
		}

		if saveAs != "" {
			if err := SaveSession(saveAs, messages); err != nil {
				fmt.Fprintf(os.Stderr, "warning: could not save session: %v\n", err)
			}
		}

		if !repl {
			return nil
		}

		fmt.Print("> ")
	}

	return scanner.Err()
}
