package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/avitamin/go-jiractl/contracts"
	jirahttp "github.com/avitamin/go-jiractl/internal/adapters/http"
	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/output"
	"github.com/avitamin/go-jiractl/internal/store"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

type invocation struct {
	v                *viper.Viper
	root             *cobra.Command
	result           *domain.Response
	session          *application.Session
	store            *store.Store
	ns               domain.Namespace
	budget, deadline int
	format           string
	command          string
}

func (i *invocation) localStore() (*store.Store, error) {
	if i.store != nil {
		return i.store, nil
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, domain.Failure("STORAGE_ERROR", "state directory unavailable", 11)
		}
		base = filepath.Join(home, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return nil, domain.Failure("STORAGE_ERROR", "state directory must be absolute", 11)
	}
	quota := int64(1073741824)
	if p, err := config.Resolve(i.v, false); err == nil {
		quota = p.ArtifactQuotaBytes
	}
	s, err := store.Open(filepath.Join(base, "jiractl"), quota)
	if err == nil {
		i.store = s
		if p, e := config.Resolve(i.v, false); e == nil {
			s.SetRetentionDays(p.ArtifactRetentionDays)
		}
	}
	return s, err
}

func (i *invocation) live(ctx context.Context) (*application.Session, error) {
	if i.session != nil {
		return i.session, nil
	}
	p, err := config.Resolve(i.v, true)
	if err != nil {
		return nil, err
	}
	client, err := jirahttp.New(p)
	if err != nil {
		return nil, err
	}
	i.ns = domain.Namespace{Kind: "jira", BaseURL: p.BaseURL, Profile: p.Name, SchemaVersion: domain.SchemaVersion}
	i.session = &application.Session{Client: client, Namespace: i.ns, OpenStore: i.localStore}
	// Failure remains visible when a workflow needs a principal-bound ref.
	_ = i.session.Identity(ctx)
	if f := domain.ContextError(ctx.Err()); f != nil {
		return nil, f
	}
	i.ns = i.session.Namespace
	return i.session, nil
}

func (i *invocation) handler(id string, fn func(context.Context, *cobra.Command, []string) (domain.Response, error)) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		i.command = id
		if (id == "snapshot.create" || id == "snapshot.resume") && !cmd.Flags().Changed("deadline-seconds") {
			i.deadline = 300
		}
		if i.budget < 1024 || i.budget > 32768 {
			f := domain.Failure("VALIDATION_FAILED", "--max-bytes must be between 1024 and 32768", 2)
			use := strings.TrimPrefix(cmd.UseLine(), "jiractl ")
			use = strings.TrimSuffix(use, " [flags]")
			f.Recovery = map[string]any{"hint": "jiractl --max-bytes 1024 " + use}
			return f
		}
		if i.deadline < 1 || i.deadline > 1800 || (i.format != "json" && i.format != "human") {
			return domain.Failure("VALIDATION_FAILED", "invalid global option", 2)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(i.deadline)*time.Second)
		defer cancel()
		r, err := fn(ctx, cmd, args)
		if err != nil {
			return err
		}
		i.result = &r
		return nil
	}
}

func executeProduct(args []string, stdout, stderr io.Writer) (exitCode int) {
	root, v := newRoot(stdout, stderr)
	i := &invocation{root: root, v: v, budget: 8192, deadline: 60, format: "json", command: "cli.parse"}
	root.PersistentFlags().IntVar(&i.budget, "max-bytes", 8192, "Maximum JSON stdout bytes (1024..32768)")
	root.PersistentFlags().IntVar(&i.deadline, "deadline-seconds", 60, "Invocation deadline")
	root.PersistentFlags().StringVar(&i.format, "format", "json", "json or human")
	var debug bool
	root.PersistentFlags().BoolVar(&debug, "debug", false, "Sanitized diagnostics")
	i.register()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	root.SetContext(ctx)
	root.SetArgs(args)
	started := time.Now()
	defer func() {
		if debug {
			// Only internal identifiers and measured values go to stderr. CLI
			// arguments, config values, Jira text and raw errors may be private.
			code := "OK"
			if i.result != nil && i.result.Error != nil {
				code = i.result.Error.Code
			} else if exitCode != 0 {
				code = "CLI_ERROR"
			}
			fmt.Fprintf(stderr, "jiractl debug command=%s result=%s exit=%d elapsed_ms=%d\n", i.command, code, exitCode, time.Since(started).Milliseconds())
		}
	}()
	cmd, err := root.ExecuteC()
	defer func() {
		if i.store != nil {
			_ = i.store.Close()
		}
	}()
	version, _ := root.Flags().GetBool("version")
	if err != nil && (version || (cmd != nil && cmd.Name() == "version")) {
		fmt.Fprintln(stderr, "Error: invalid version invocation or configuration")
		return 1
	}
	if err == nil && i.result == nil {
		return 0
	}
	profile := v.GetString("profile")
	if profile == "" || len(profile) > 128 || strings.ContainsAny(profile, "\r\n\t") {
		profile = "default"
	}
	if i.ns.Kind == "" {
		i.ns = domain.Namespace{Kind: "local", Profile: profile, SchemaVersion: domain.SchemaVersion}
	}
	if err != nil {
		var typed *domain.Error
		if !errors.As(err, &typed) {
			typed = domain.ContextError(err)
			if typed == nil {
				typed = parseFailure(args, cmd, err)
			}
		}
		r := domain.ErrorResponse(i.command, profile, typed)
		i.result = &r
	}
	if i.budget < 1024 || i.budget > 32768 {
		i.budget = 8192
	}
	if i.session != nil {
		i.ns = i.session.Namespace
	}
	// Open storage only when a result really needs spill.
	b, _ := json.Marshal(i.result)
	if len(b)+1 > i.budget && i.store == nil {
		if _, e := i.localStore(); e != nil {
			r := domain.ErrorResponse(i.command, profile, e)
			i.result = &r
		}
	}
	encoded, e := output.Encode(context.Background(), *i.result, i.budget, i.ns, i.store, func(ref string, data any) string {
		return i.artifactSpillHint(cmd, ref, data)
	})
	if e != nil {
		r := domain.ErrorResponse(i.command, profile, e)
		i.result = &r
		encoded, _ = json.Marshal(r)
		encoded = append(encoded, '\n')
	}
	if i.format == "human" {
		var pretty bytes.Buffer
		if json.Indent(&pretty, encoded, "", "  ") == nil && pretty.Len() <= i.budget {
			encoded = pretty.Bytes()
		}
	}
	if _, err := stdout.Write(encoded); err != nil {
		return 11
	}
	if i.result.Error != nil {
		return i.result.Error.Exit
	}
	return 0
}

func parseFailure(args []string, cmd *cobra.Command, parseErr error) *domain.Error {
	f := domain.Failure("VALIDATION_FAILED", "invalid command arguments or configuration", 2)
	setHint := func(message, hint string) *domain.Error {
		f.Message = message
		f.Recovery = map[string]any{"hint": hint}
		return f
	}
	if len(args) == 1 && args[0] == "brief" {
		return setHint(`unknown command "brief"`, "jiractl issue get KEY --preset brief")
	}
	if hasExactArg(args, "--sections") && len(args) >= 2 && args[0] == "issue" && args[1] == "get" {
		return setHint(`unknown flag "--sections" for "issue get"`, "jiractl issue section KEY description")
	}
	if parseErr != nil && strings.Contains(parseErr.Error(), "unknown flag") && cmd != nil && cmd != cmd.Root() {
		name := strings.TrimPrefix(cmd.CommandPath(), "jiractl ")
		return setHint(`unknown flag for "`+name+`"`, "jiractl "+safeUseLine(cmd))
	}
	if cmd != nil && cmd != cmd.Root() {
		return setHint("invalid arguments for "+cmd.CommandPath(), "jiractl "+safeUseLine(cmd))
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return setHint("unknown command", "list available commands with jiractl --help")
	}
	return setHint(f.Message, "list available commands with jiractl --help")
}

func safeUseLine(cmd *cobra.Command) string {
	return strings.TrimPrefix(cmd.UseLine(), "jiractl ")
}

func hasExactArg(args []string, wanted string) bool {
	for _, arg := range args {
		if arg == wanted || strings.HasPrefix(arg, wanted+"=") {
			return true
		}
	}
	return false
}

func (i *invocation) register() {
	describe := &cobra.Command{Use: "describe COMMAND_ID", Short: "Describe one command", Args: cobra.ExactArgs(1)}
	describe.Flags().String("section", "summary", "summary, input, output, errors")
	describe.RunE = i.handler("describe", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		section, _ := cmd.Flags().GetString("section")
		if section != "summary" && section != "input" && section != "output" && section != "errors" {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "invalid describe section", 2)
		}
		b, _ := contracts.Files.ReadFile("commands.json")
		var registry struct {
			Commands []map[string]any `json:"commands"`
		}
		_ = json.Unmarshal(b, &registry)
		for _, entry := range registry.Commands {
			if entry["id"] == args[0] {
				entry["availability"] = "planned"
				if supported(args[0]) {
					entry["availability"] = "implemented"
				}
				var data any = entry
				switch section {
				case "input":
					data = map[string]any{"id": entry["id"], "syntax": entry["syntax"], "options": entry["options"]}
				case "output":
					schema, _ := contracts.Files.ReadFile("response.schema.json")
					data = map[string]any{"data_model": entry["data_model"], "envelope": json.RawMessage(schema)}
				case "errors":
					data = map[string]any{"exit_codes": []int{0, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 70, 130}}
				}
				return domain.Success("describe", i.v.GetString("profile"), "local", data), nil
			}
		}
		return domain.Response{}, domain.Failure("VALIDATION_FAILED", "unknown command identifier", 2)
	})
	i.root.AddCommand(describe)
	doctor := &cobra.Command{Use: "doctor", Short: "Validate configuration and connectivity", Args: cobra.NoArgs}
	doctor.Flags().Bool("probe", false, "Read deployment diagnostics")
	doctor.RunE = i.handler("doctor", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		p, err := config.Resolve(i.v, false)
		if err != nil {
			return domain.Response{}, err
		}
		probe, _ := cmd.Flags().GetBool("probe")
		data := map[string]any{"configuration": "valid", "deployment": p.Deployment, "probed": probe}
		if !probe {
			return domain.Success("doctor", p.Name, "local", data), nil
		}
		s, err := i.live(ctx)
		if err != nil {
			return domain.Response{}, err
		}
		var info struct {
			Version     string `json:"version"`
			BuildNumber string `json:"buildNumber"`
		}
		if e := s.Client.Read(ctx, "server_info", "", nil, nil, &info); e != nil {
			data["server_info"] = map[string]any{"state": "unavailable", "error": domain.AsError(e).Code}
		} else {
			data["server_info"] = info
		}
		data["identity_available"] = s.Namespace.Principal != ""
		var result json.RawMessage
		if e := s.Client.Read(ctx, "search", "", nil, map[string]any{"jql": "", "maxResults": 1, "fields": []string{"id"}}, &result); e != nil {
			data["search"] = map[string]any{"state": "unavailable", "error": domain.AsError(e).Code}
		} else {
			data["search"] = map[string]any{"state": "available"}
		}
		return domain.Success("doctor", p.Name, "jira", data), nil
	})
	i.root.AddCommand(doctor)
	capabilities := &cobra.Command{Use: "capabilities", Short: "Show Jira capabilities", Args: cobra.NoArgs}
	capabilities.Flags().Bool("refresh", false, "Refresh read capability evidence")
	capabilities.RunE = i.handler("capabilities", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		refresh, _ := cmd.Flags().GetBool("refresh")
		principalAvailable := false
		if refresh {
			s, err := i.live(ctx)
			if err != nil {
				return domain.Response{}, err
			}
			principalAvailable = s.Namespace.Principal != ""
		}
		b, _ := contracts.Files.ReadFile("commands.json")
		var registry struct {
			Commands []struct {
				ID        string `json:"id"`
				Semantics string `json:"semantics"`
			}
		}
		_ = json.Unmarshal(b, &registry)
		items := []map[string]any{}
		for _, entry := range registry.Commands {
			state := "unsupported"
			evidence := "not implemented"
			if supported(entry.ID) {
				state = "unknown"
				evidence = "implemented; target operation not probed"
				if entry.Semantics == "local" {
					state = "supported"
					evidence = "local implementation"
				}
			}
			items = append(items, map[string]any{"operation": entry.ID, "state": state, "evidence": evidence, "checked_at": time.Now().UTC().Format(time.RFC3339Nano)})
		}
		return domain.Success("capabilities", i.v.GetString("profile"), "local", map[string]any{"items": items, "identity_available": principalAvailable, "refreshed": refresh}), nil
	})
	i.root.AddCommand(capabilities)
	i.registerReads()
	i.registerArtifacts()
	i.registerSnapshots()
	if writePreview {
		i.registerChanges()
		i.registerMetadata()
	}
}

func supported(id string) bool {
	switch id {
	case "describe", "doctor", "capabilities", "issue.get", "issues.search", "fields.search", "issue.section", "artifact.read":
		return true
	case "snapshot.create", "snapshot.resume", "snapshot.show", "snapshot.read", "snapshot.diff":
		return true
	case "change.plan", "change.show", "change.approve", "change.apply", "change.reconcile", "metadata.edit", "metadata.transitions":
		return writePreview
	case "artifact.export", "artifact.prune":
		return true
	}
	return false
}

func readText(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", domain.Failure("VALIDATION_FAILED", "input file unavailable", 2)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(b) > 1<<20 {
		return "", domain.Failure("VALIDATION_FAILED", "input file exceeds limit or cannot be read", 2)
	}
	return strings.TrimSpace(string(b)), nil
}
