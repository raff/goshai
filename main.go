package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"time"
)

// multiFlag supports repeatable -f flags.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ", ") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// isInteractiveStdin reports whether stdin is an interactive terminal (as opposed
// to a pipe/redirect), used to decide whether to enter REPL mode.
func isInteractiveStdin() bool {
	info, err := os.Stdin.Stat()
	return err == nil && (info.Mode()&os.ModeCharDevice) != 0
}

// getEnvArg get the value of -e/--env from args without parsing all flags
// (to select the right config environment before flag.Parse).
func getEnvArg(args []string) string {
	var envName string

	efs := flag.NewFlagSet("early", flag.ContinueOnError)
	efs.SetOutput(io.Discard) // suppress error output
	efs.StringVar(&envName, "e", "", "environment to use (default: first in config)")
	efs.StringVar(&envName, "env", "", "environment to use (default: first in config)")
	_ = efs.Parse(args)

	return envName
}

// fuzzyMatchModel returns the best match for input against the server model list,
// using a local cache keyed by serverURL to avoid a network call on every run.
// Returns ("", false) when no candidate is found.
func fuzzyMatchModel(ctx context.Context, client *Client, serverURL, input string) (string, bool) {
	cache := LoadModelsCache()
	ids, cached := cache.CachedModels(serverURL)
	if !cached {
		infos, err := client.ListModels(ctx)
		if err != nil {
			return "", false
		}
		ids = make([]string, 0, len(infos))
		for _, m := range infos {
			ids = append(ids, m.ID)
		}
		if cache == nil {
			cache = ModelsCache{}
		}
		cache[serverURL] = ModelsCacheEntry{Models: ids, UpdatedAt: time.Now()}
		SaveModelsCache(cache)
	}

	inputLower := strings.ToLower(input)
	var prefixMatches, containsMatches []string

	for _, id := range ids {
		idLower := strings.ToLower(id)
		if idLower == inputLower {
			return id, true
		}
		if strings.HasPrefix(idLower, inputLower) {
			prefixMatches = append(prefixMatches, id)
		} else if strings.Contains(idLower, inputLower) {
			containsMatches = append(containsMatches, id)
		}
	}

	candidates := prefixMatches
	if len(candidates) == 0 {
		candidates = containsMatches
	}
	if len(candidates) == 0 {
		return "", false
	}

	sort.Strings(candidates)
	if len(candidates) > 1 {
		fmt.Fprintf(os.Stderr, "warning: %q matches multiple models: %s; using %q\n",
			input, strings.Join(candidates, ", "), candidates[0])
	}
	return candidates[0], true
}

// resolveModelName resolves a user-supplied model name via configured aliases
// first, then falls back to a fuzzy match against the server's model list.
// Returns name unchanged if neither resolves it.
func resolveModelName(ctx context.Context, client *Client, name string) string {
	if aliases, err := LoadAliases(); err == nil {
		if full, ok := aliases[name]; ok {
			return full
		}
	}
	if resolved, ok := fuzzyMatchModel(ctx, client, client.BaseURL, name); ok {
		return resolved
	}
	return name
}

// printModelList fetches the available models from the server and prints them,
// annotating any that have a configured alias.
func printModelList(ctx context.Context, client *Client, w io.Writer) error {
	modelInfos, err := client.ListModels(ctx)
	if err != nil {
		return err
	}
	reverseAliases := map[string]string{}
	if aliases, err := LoadAliases(); err == nil {
		for alias, full := range aliases {
			reverseAliases[full] = alias
		}
	}
	ids := make([]string, 0, len(modelInfos))
	for _, m := range modelInfos {
		ids = append(ids, m.ID)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if alias, ok := reverseAliases[id]; ok {
			fmt.Fprintf(w, "  %s (%s)\n", id, alias)
		} else {
			fmt.Fprintln(w, " ", id)
		}
	}
	return nil
}

// printSessionList prints all saved sessions with their message count and last-modified time.
func printSessionList(w io.Writer) error {
	sessions, err := ListSessions()
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		fmt.Fprintln(w, "(no sessions saved)")
		return nil
	}
	for _, s := range sessions {
		fmt.Fprintf(w, "  %-20s  %3d messages  %s\n", s.Name, s.Messages, s.Modified.Format("2006-01-02 15:04"))
	}
	return nil
}

func main() {
	var (
		files          multiFlag
		promptName     string
		model          string
		serverURL      string
		token          string
		listPrompts    bool
		listModels     bool
		listEnvs       bool
		listAliases    bool
		setAlias       string
		setDefault     string
		writeConfig    bool
		readConfig     bool
		noStream       bool
		thinking       bool
		thinkingBudget int
		sessionName    string
		renameTo       string
		listSessions   bool
		genPrompt      bool
		envName        string
		verbose        bool
		stats          bool
		harness        bool
		mcpNames       multiFlag
	)

	// Pre-scan for -e so LoadConfig can select the right environment
	// before flag.Parse (needed so flag.Usage shows the correct settings).
	earlyEnv := getEnvArg(os.Args[1:])

	// Load config before flag.Parse so flag.Usage can show current settings.
	cfg, err := LoadConfig(earlyEnv)
	var earlyConfigErr error
	if err != nil {
		if !isEnvNotFound(err) {
			log.Fatal("config error: ", err)
		}
		earlyConfigErr = err
	}
	dir, _ := configDir() // best-effort; empty string if unavailable

	flag.Var(&files, "f", "file to include as context (repeatable)")
	flag.Var(&files, "file", "file to include as context (repeatable)")
	flag.StringVar(&promptName, "p", "", "named system prompt")
	flag.StringVar(&promptName, "prompt", "", "named system prompt")
	flag.StringVar(&model, "m", "", "model name override (alias or prefix supported)")
	flag.StringVar(&model, "model", "", "model name override (alias or prefix supported)")
	flag.StringVar(&serverURL, "u", "", "server URL override")
	flag.StringVar(&serverURL, "url", "", "server URL override")
	flag.StringVar(&token, "t", "", "auth token override")
	flag.StringVar(&token, "token", "", "auth token override")
	flag.BoolVar(&listPrompts, "P", false, "list available named prompts")
	flag.BoolVar(&listPrompts, "prompts", false, "list available named prompts")
	flag.BoolVar(&listModels, "M", false, "list available models (requires server URL)")
	flag.BoolVar(&listModels, "models", false, "list available models (requires server URL)")
	flag.BoolVar(&listAliases, "A", false, "list model aliases")
	flag.BoolVar(&listAliases, "aliases", false, "list model aliases")
	flag.StringVar(&setAlias, "a", "", "set a model alias (format: alias=model-name)")
	flag.StringVar(&setAlias, "alias", "", "set a model alias (format: alias=model-name)")
	flag.BoolVar(&noStream, "n", false, "disable streaming (non-streaming mode)")
	flag.BoolVar(&noStream, "no-stream", false, "disable streaming (non-streaming mode)")
	flag.BoolVar(&thinking, "thinking", false, "enable extended thinking / reasoning")
	flag.IntVar(&thinkingBudget, "thinking-budget", 0, "token budget for thinking (default 10000 when thinking is enabled)")
	flag.BoolVar(&writeConfig, "W", false, "write current configuration to config.yaml and create default prompts.yaml")
	flag.BoolVar(&writeConfig, "write-config", false, "write current configuration to config.yaml and create default prompts.yaml")
	flag.BoolVar(&readConfig, "R", false, "print full configuration for the selected environment (token included)")
	flag.BoolVar(&readConfig, "read-config", false, "print full configuration for the selected environment (token included)")
	flag.StringVar(&sessionName, "s", "", "session name to continue (creates if new); omit to start fresh and save to 'last'")
	flag.StringVar(&sessionName, "session", "", "session name to continue (creates if new); omit to start fresh and save to 'last'")
	flag.StringVar(&renameTo, "r", "", "rename the 'last' session to a new name and exit")
	flag.StringVar(&renameTo, "rename", "", "rename the 'last' session to a new name and exit")
	flag.BoolVar(&listSessions, "S", false, "list available sessions")
	flag.BoolVar(&listSessions, "sessions", false, "list available sessions")
	flag.BoolVar(&genPrompt, "G", false, "generate reusable prompt from session history")
	flag.BoolVar(&genPrompt, "gen-prompt", false, "generate reusable prompt from session history")
	flag.StringVar(&envName, "e", "", "environment to use (default: first in config)")
	flag.StringVar(&envName, "env", "", "environment to use (default: first in config)")
	flag.BoolVar(&listEnvs, "E", false, "list configured environments")
	flag.BoolVar(&listEnvs, "envs", false, "list configured environments")
	flag.StringVar(&setDefault, "D", "", "set the default environment")
	flag.StringVar(&setDefault, "set-default", "", "set the default environment")
	flag.BoolVar(&verbose, "v", false, "verbose: log HTTP requests and responses to stderr")
	flag.BoolVar(&verbose, "verbose", false, "verbose: log HTTP requests and responses to stderr")
	flag.BoolVar(&stats, "stat", false, "print token usage and performance stats after each response")
	flag.BoolVar(&stats, "stats", false, "print token usage and performance stats after each response")
	flag.BoolVar(&harness, "H", false, "harness mode: interactive REPL where the model can execute shell commands (DANGEROUS: no confirmation)")
	flag.BoolVar(&harness, "harness", false, "harness mode: interactive REPL where the model can execute shell commands (DANGEROUS: no confirmation)")

	flag.Var(&mcpNames, "mcp", "MCP server(s) from mcp.yaml to offer as tools (comma-separated, repeatable)")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: goshai [flags] [prompt...]\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		fmt.Fprintf(os.Stderr, "  -f, -file <path>    file to include as context (repeatable)\n")
		fmt.Fprintf(os.Stderr, "  -p, -prompt <name>  named system prompt\n")
		fmt.Fprintf(os.Stderr, "  -m, -model <name>   model name, alias, or prefix\n")
		fmt.Fprintf(os.Stderr, "  -u, -url <url>      server URL override\n")
		fmt.Fprintf(os.Stderr, "  -t, -token <tok>    auth token override\n")
		fmt.Fprintf(os.Stderr, "  -n, -no-stream      disable streaming\n")
		fmt.Fprintf(os.Stderr, "  -thinking           enable extended thinking / reasoning\n")
		fmt.Fprintf(os.Stderr, "  -thinking-budget N  token budget for thinking (default %d)\n", defaultThinkingBudget)
		fmt.Fprintf(os.Stderr, "  -e, -env <name>     select named environment from config\n")
		fmt.Fprintf(os.Stderr, "  -E, -envs           list configured environments\n")
		fmt.Fprintf(os.Stderr, "  -D, -set-default <name>  set the default environment\n")
		fmt.Fprintf(os.Stderr, "  -v, -verbose        log HTTP requests and responses to stderr\n")
		fmt.Fprintf(os.Stderr, "  -stat, -stats       print token usage and performance stats (in REPL, also running session totals)\n")
		fmt.Fprintf(os.Stderr, "  -P, -prompts        list available named prompts\n")
		fmt.Fprintf(os.Stderr, "  -M, -models         list available models (requires server URL)\n")
		fmt.Fprintf(os.Stderr, "  -A, -aliases        list model aliases\n")
		fmt.Fprintf(os.Stderr, "  -a, -alias <k=v>    set a model alias (e.g. -a mini=gpt-4o-mini)\n")
		fmt.Fprintf(os.Stderr, "  -W, -write-config   save config and create default prompts.yaml if missing\n")
		fmt.Fprintf(os.Stderr, "  -R, -read-config    print full configuration for the selected environment (token included)\n")
		fmt.Fprintf(os.Stderr, "  -s, -session <name> continue named session (default: save to 'last')\n")
		fmt.Fprintf(os.Stderr, "  -r, -rename <name>  rename 'last' session to a new name\n")
		fmt.Fprintf(os.Stderr, "  -S, -sessions       list available sessions\n")
		fmt.Fprintf(os.Stderr, "  -G, -gen-prompt     generate reusable prompt from session history\n")
		fmt.Fprintf(os.Stderr, "  -H, -harness        harness mode: interactive REPL, model can run shell commands (DANGEROUS)\n")
		fmt.Fprintf(os.Stderr, "  -mcp <names>        use tools from MCP servers in mcp.yaml (comma-separated, no confirmation)\n")
		fmt.Fprintf(os.Stderr, "\nCurrent configuration:\n")
		fmt.Fprintf(os.Stderr, "  config:  %s\n", configFilePath(dir, "config.yaml"))
		fmt.Fprintf(os.Stderr, "  prompts: %s\n", configFilePath(dir, "prompts.yaml"))
		fmt.Fprintf(os.Stderr, "  mcp:     %s\n", configFilePath(dir, "mcp.yaml"))
		if earlyEnv != "" {
			fmt.Fprintf(os.Stderr, "  env:     %s\n", earlyEnv)
		}
		fmt.Fprintf(os.Stderr, "  url:     %s\n", strOrDefault(cfg.URL, "(not set)"))
		fmt.Fprintf(os.Stderr, "  model:   %s\n", strOrDefault(cfg.Model, "(not set)"))
		fmt.Fprintf(os.Stderr, "  stream:  %v\n", !cfg.NoStream)
		fmt.Fprintf(os.Stderr, "  think:   %v\n", cfg.Think)
	}

	flag.Parse()

	if earlyConfigErr != nil && !writeConfig && !readConfig && !listEnvs {
		log.Fatal("config error: ", earlyConfigErr)
	}

	if listEnvs {
		envs, defaultEnv, err := ListConfigs()
		if err != nil {
			log.Fatal("config error: ", err)
		}
		if len(envs) == 0 {
			fmt.Println("(no environments configured)")
			return
		}
		for i, e := range envs {
			name := e.Name
			if name == "" {
				name = "(default)"
			}
			isDefault := (defaultEnv != "" && e.Name == defaultEnv) || (defaultEnv == "" && i == 0)
			marker := "  "
			if isDefault {
				marker = "* "
			}
			fmt.Printf("%s%-20s  %-40s  %s\n", marker, name, strOrDefault(e.URL, "(no url)"), strOrDefault(e.Model, "(no model)"))
		}
		return
	}

	if setDefault != "" {
		if err := SetDefaultEnv(setDefault); err != nil {
			log.Fatal("set-default error: ", err)
		}
		fmt.Printf("default environment set to %q\n", setDefault)
		return
	}

	// If -e was specified after flag.Parse but differs from the pre-scanned value,
	// reload the config for the correct environment.
	if envName != earlyEnv {
		cfg, err = LoadConfig(envName)
		if err != nil {
			if (writeConfig || readConfig) && isEnvNotFound(err) {
				cfg = Config{Name: envName}
			} else {
				log.Fatal("config error: ", err)
			}
		}
	} else if earlyConfigErr != nil && (writeConfig || readConfig) {
		cfg = Config{Name: envName}
	}

	if readConfig {
		name := cfg.Name
		if name == "" {
			name = "(default)"
		}
		fmt.Printf("env:            %s\n", name)
		fmt.Printf("url:            %s\n", strOrDefault(cfg.URL, "(not set)"))
		fmt.Printf("token:          %s\n", strOrDefault(cfg.Token, "(not set)"))
		fmt.Printf("model:          %s\n", strOrDefault(cfg.Model, "(not set)"))
		fmt.Printf("prompt:         %s\n", strOrDefault(cfg.Prompt, "(not set)"))
		fmt.Printf("stream:         %v\n", !cfg.NoStream)
		fmt.Printf("think:          %v\n", cfg.Think)
		if cfg.ThinkingBudget != 0 {
			fmt.Printf("thinking-budget: %d\n", cfg.ThinkingBudget)
		}
		return
	}

	prompts, err := LoadPrompts()
	if err != nil {
		log.Fatal("prompts error: ", err)
	}

	if listSessions {
		if err := printSessionList(os.Stdout); err != nil {
			log.Fatal("sessions error: ", err)
		}
		return
	}

	if renameTo != "" {
		if err := RenameSession(defaultSessionName, renameTo); err != nil {
			log.Fatal("rename error: ", err)
		}
		fmt.Printf("renamed '%s' → '%s'\n", defaultSessionName, renameTo)
		return
	}

	if listPrompts {
		if len(prompts) == 0 {
			fmt.Println("(no prompts configured)")
			return
		}
		names := make([]string, 0, len(prompts))
		for k := range prompts {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Printf("  %-20s %s\n", name, prompts[name])
		}
		return
	}

	if listAliases {
		aliases, err := LoadAliases()
		if err != nil {
			log.Fatal("aliases error: ", err)
		}
		if len(aliases) == 0 {
			fmt.Println("(no aliases configured)")
			return
		}
		names := make([]string, 0, len(aliases))
		for k := range aliases {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Printf("  %-20s %s\n", name, aliases[name])
		}
		return
	}

	if setAlias != "" {
		parts := strings.SplitN(setAlias, "=", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			log.Fatal("alias format must be alias=model-name (e.g. -a mini=gpt-4o-mini)")
		}
		aliases, err := LoadAliases()
		if err != nil {
			log.Fatal("aliases error: ", err)
		}
		aliases[parts[0]] = parts[1]
		if err := SaveAliases(aliases); err != nil {
			log.Fatal("save aliases error: ", err)
		}
		fmt.Printf("alias %q → %q saved\n", parts[0], parts[1])
		return
	}

	// Merge: flag > config > default
	modelFlag := model // remember whether -m was explicitly given
	if serverURL == "" {
		serverURL = cfg.URL
	}
	if token == "" {
		token = cfg.Token
	}
	if model == "" {
		model = cfg.Model
	}
	if promptName == "" {
		promptName = cfg.Prompt
	}
	if promptName == "" {
		promptName = "default"
	}
	if !noStream {
		noStream = cfg.NoStream
	}
	if !thinking {
		thinking = cfg.Think
	}
	if thinkingBudget == 0 {
		thinkingBudget = cfg.ThinkingBudget
	}

	if writeConfig {
		effective := Config{
			Name:           envName,
			URL:            serverURL,
			Token:          token,
			Model:          model,
			Prompt:         promptName,
			NoStream:       noStream,
			Think:          thinking,
			ThinkingBudget: thinkingBudget,
		}
		if err := SaveConfig(effective); err != nil {
			log.Fatal("write config error: ", err)
		}
		if err := SaveDefaultPrompts(); err != nil {
			log.Fatal("write prompts error: ", err)
		}
		return
	}

	if serverURL == "" {
		log.Fatal("no server URL configured; use -u flag or set url in config.yaml")
	}

	client := NewClient(serverURL, token, verbose)

	if listModels {
		if err := printModelList(context.Background(), client, os.Stdout); err != nil {
			log.Fatal("models error: ", err)
		}
		return
	}

	// Resolve model: alias lookup first, then fuzzy match against server model list
	// if -m was explicitly given and the alias didn't resolve it.
	aliasResolved := false
	if model != "" {
		if aliases, err := LoadAliases(); err == nil {
			if full, ok := aliases[model]; ok {
				model = full
				aliasResolved = true
			}
		}
	}
	if modelFlag != "" && !aliasResolved {
		if resolved, ok := fuzzyMatchModel(context.Background(), client, serverURL, model); ok {
			model = resolved
		}
	}

	if model == "" {
		log.Fatal("no model configured; use -m flag or set model in config.yaml")
	}

	if genPrompt {
		name := defaultSessionName
		if sessionName != "" {
			name = sessionName
		}
		genMsgs, err := LoadSession(name)
		if err != nil {
			log.Fatal("session error: ", err)
		}
		if len(genMsgs) == 0 {
			log.Fatalf("session %q is empty or does not exist", name)
		}
		cleaned := stripFileBlocks(genMsgs)
		metaMessages := []Message{
			{Role: RoleSystem, Content: "You are an expert at distilling conversations into clear, reusable prompts."},
			{Role: RoleUser, Content: buildGenPromptRequest(cleaned)},
		}
		content, _, err := client.ChatCompletion(context.Background(), model, metaMessages, ChatOptions{})
		if err != nil {
			log.Fatal("API error: ", err)
		}
		fmt.Println(content)
		return
	}

	// Resolve user prompt: positional args take precedence; fall back to stdin if piped.
	var userPrompt string
	if args := flag.Args(); len(args) > 0 {
		userPrompt = strings.Join(args, " ")
	} else {
		// Check if stdin is a pipe/redirect (not an interactive terminal).
		info, err := os.Stdin.Stat()
		if err == nil && (info.Mode()&os.ModeCharDevice) == 0 {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				log.Fatal("stdin read error: ", err)
			}
			userPrompt = strings.TrimRight(string(data), "\n")
		}
	}

	// An initial prompt (from args, -f, or piped stdin) is optional: without one,
	// and with an interactive terminal, we drop into a REPL and seed only the
	// system message. Without one, and without a terminal, there's nothing to do.
	hasInitialPrompt := len(files) > 0 || userPrompt != ""
	interactiveStdin := isInteractiveStdin()
	if !hasInitialPrompt && !interactiveStdin {
		flag.Usage()
		os.Exit(1)
	}
	// repl is true only when nothing was supplied up front and we can read more
	// turns from a terminal; a prompt given on the command line (or piped in)
	// always gets exactly one answer, then the process exits.
	repl := !hasInitialPrompt && interactiveStdin

	systemPrompt := prompts[promptName]
	if promptName != "default" && systemPrompt == "" {
		fmt.Fprintf(os.Stderr, "warning: prompt %q not found, proceeding without system prompt\n", promptName)
	}

	// Determine which session to save to; load history if continuing a named session.
	saveAs := defaultSessionName
	var messages []Message

	if sessionName != "" {
		saveAs = sessionName
		messages, err = LoadSession(sessionName)
		if err != nil {
			log.Fatal("session error: ", err)
		}
		// New named session: prepend system prompt if one was resolved.
		if len(messages) == 0 && systemPrompt != "" {
			messages = append(messages, Message{Role: RoleSystem, Content: systemPrompt})
		}
		if hasInitialPrompt {
			userMsg, err := buildUserMessage(files, userPrompt)
			if err != nil {
				log.Fatal(err)
			}
			messages = append(messages, userMsg)
		}
	} else if !hasInitialPrompt {
		// Fresh REPL with no initial prompt: seed only the system message.
		if systemPrompt != "" {
			messages = []Message{{Role: RoleSystem, Content: systemPrompt}}
		}
	} else {
		// No session flag: start fresh, will be saved to "last".
		messages, err = BuildMessages(systemPrompt, files, userPrompt)
		if err != nil {
			log.Fatal(err)
		}
	}

	opts := ChatOptions{Think: thinking, ThinkingBudget: thinkingBudget, Stats: stats}

	var tools []Tool
	if len(mcpNames) > 0 {
		tools, err = ConnectMCPTools(context.Background(), strings.Split(strings.Join(mcpNames, ","), ","), verbose)
		if err != nil {
			log.Fatal("mcp error: ", err)
		}
	}
	if harness {
		tools = append([]Tool{shellTool}, tools...)
	}

	if len(tools) > 0 {
		if err := RunHarness(context.Background(), client, model, messages, opts, tools, saveAs, repl); err != nil {
			log.Fatal(err)
		}
		return
	}

	if err := RunChat(context.Background(), client, model, messages, opts, saveAs, repl, noStream); err != nil {
		log.Fatal(err)
	}
}

func printStats(w io.Writer, u Usage, elapsed, ttft time.Duration) {
	fmt.Fprintf(w, "\n--- stats ---\n")
	fmt.Fprintf(w, "  tokens:  prompt=%d  completion=%d  total=%d\n",
		u.PromptTokens, u.CompletionTokens, u.TotalTokens)
	fmt.Fprintf(w, "  time:    %.2fs", elapsed.Seconds())
	if ttft > 0 {
		fmt.Fprintf(w, "  ttft=%.2fs", ttft.Seconds())
	}
	if u.CompletionTokens > 0 && elapsed > 0 {
		genTime := elapsed
		if ttft > 0 {
			genTime = elapsed - ttft
		}
		tps := float64(u.CompletionTokens) / genTime.Seconds()
		fmt.Fprintf(w, "  tps=%.1f", tps)
	}
	fmt.Fprintln(w)
}

// printTotalStats prints the running grand total of token usage across a REPL
// session, summed over n API requests.
func printTotalStats(w io.Writer, u Usage, n int) {
	fmt.Fprintf(w, "  session:  requests=%d  prompt=%d  completion=%d  total=%d\n",
		n, u.PromptTokens, u.CompletionTokens, u.TotalTokens)
}
