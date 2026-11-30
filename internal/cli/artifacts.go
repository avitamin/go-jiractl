package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
	"github.com/spf13/cobra"
)

func (i *invocation) offlineNamespace() domain.Namespace {
	ns := domain.Namespace{Kind: "local", Profile: i.v.GetString("profile"), SchemaVersion: domain.SchemaVersion}
	if p, err := config.Resolve(i.v, false); err == nil {
		ns.Kind = "jira"
		ns.BaseURL = p.BaseURL
	}
	i.ns = ns
	return ns
}

func (i *invocation) registerArtifacts() {
	artifact := &cobra.Command{Use: "artifact", Short: "Read or export locally stored results"}
	read := &cobra.Command{Use: "read REF", Args: cobra.ExactArgs(1)}
	read.Flags().String("pointer", "", "RFC 6901 JSON pointer")
	read.Flags().Int("offset", 0, "Array offset")
	read.Flags().Int("limit", 10, "Array count")
	read.Flags().Int("char-offset", 0, "Unicode code point offset")
	read.Flags().Int("char-limit", 2000, "Unicode code point count")
	read.RunE = i.handler("artifact.read", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		chars := cmd.Flags().Changed("char-offset") || cmd.Flags().Changed("char-limit")
		if chars && (cmd.Flags().Changed("offset") || cmd.Flags().Changed("limit")) {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "cannot mix array and character ranges", 2)
		}
		pointer, _ := cmd.Flags().GetString("pointer")
		offset, _ := cmd.Flags().GetInt("offset")
		limit, _ := cmd.Flags().GetInt("limit")
		if chars {
			offset, _ = cmd.Flags().GetInt("char-offset")
			limit, _ = cmd.Flags().GetInt("char-limit")
		}
		requestedLimit := limit
		s, err := i.localStore()
		if err != nil {
			return domain.Response{}, err
		}
		data, meta, ns, err := i.loadArtifact(ctx, s, args[0])
		if err != nil {
			return domain.Response{}, err
		}
		resolved, err := application.ResolveJSONPointer(data, pointer)
		if err != nil {
			return domain.Response{}, err
		}
		var resolvedRunes []rune
		if chars {
			text, ok := resolved.(string)
			if !ok || !utf8.ValidString(text) {
				return domain.Response{}, domain.Failure("VALIDATION_FAILED", "character range requires string", 2)
			}
			resolvedRunes = []rune(text)
		}
		build := func(candidate int) (domain.Response, any, error) {
			if err := domain.ContextError(ctx.Err()); err != nil {
				return domain.Response{}, nil, err
			}
			var value any
			var cont map[string]any
			var err error
			if chars {
				value, cont, err = application.SelectJSONRunes(resolvedRunes, pointer, offset, candidate)
			} else {
				value, cont, err = application.SelectJSONValue(resolved, pointer, offset, candidate, false)
			}
			if err != nil {
				return domain.Response{}, nil, err
			}
			r := domain.Success("artifact.read", ns.Profile, "artifact", value)
			r.Meta = meta
			r.Meta.Hint = ""
			if meta.Pagination != nil {
				r.Meta.SourcePagination = meta.Pagination
				r.Meta.Pagination = nil
			}
			r.Meta.Source = "artifact"
			r.Meta.Delivery = "inline"
			if total, ok := continuationInt(cont, "total"); ok {
				delete(cont, "total")
				items := value.([]any)
				returned := len(items)
				r.Meta.Pagination = &domain.Pagination{Returned: returned, Total: &total}
			}
			r.Meta.Continuation = cont
			if next, ok := continuationInt(cont, "next_offset"); ok {
				pageLimit := requestedLimit
				if items, ok := value.([]any); ok && len(items) > 0 {
					pageLimit = len(items)
				}
				r.Meta.Hint = i.artifactReadCommand(cmd, args[0], pointer, next, pageLimit, false)
			} else if next, ok := continuationInt(cont, "next_char_offset"); ok {
				r.Meta.Hint = i.artifactReadCommand(cmd, args[0], pointer, next, requestedLimit, true)
			}
			if !meta.Complete {
				r.Status = "partial"
				r.Error = domain.Failure("PARTIAL_RESULT", "source artifact is incomplete", 9)
			}
			return r, value, nil
		}
		fits := func(r domain.Response) bool {
			b, _ := json.Marshal(r)
			return len(b)+1 <= i.budget
		}
		r, value, err := build(limit)
		if err != nil {
			return domain.Response{}, err
		}
		if fits(r) {
			return r, nil
		}
		maximum := 0
		switch selected := value.(type) {
		case []any:
			maximum = len(selected)
		case string:
			if chars {
				maximum = min(limit, len(resolvedRunes)-offset)
			}
		}
		best := 0
		var bestResponse domain.Response
		for low, high := 1, maximum; low <= high; {
			if err := domain.ContextError(ctx.Err()); err != nil {
				return domain.Response{}, err
			}
			middle := low + (high-low)/2
			candidate, _, err := build(middle)
			if err != nil {
				return domain.Response{}, err
			}
			if fits(candidate) {
				best, bestResponse = middle, candidate
				low = middle + 1
			} else {
				high = middle - 1
			}
		}
		if best > 0 {
			return bestResponse, nil
		}
		f := domain.Failure("OUTPUT_BUDGET_EXCEEDED", "requested artifact value exceeds output budget", 7)
		f.Recovery = map[string]any{"hint": "increase --max-bytes up to 32768 or select a narrower JSON pointer"}
		if !chars {
			base := pointer
			if items, ok := value.([]any); ok && len(items) > 0 {
				base = strings.TrimSuffix(pointer, "/") + "/" + strconv.Itoa(offset)
				value = items[0]
			}
			if target, ok := largestStringPointer(value, base); ok {
				candidate := i.artifactReadCommand(cmd, args[0], target, 0, 2000, true)
				trial := *f
				trial.Recovery = map[string]any{"hint": candidate}
				if errorFitsBudget(i.command, ns.Profile, &trial, i.budget) {
					f.Recovery = trial.Recovery
				}
			}
		}
		return domain.Response{}, f
	})
	artifact.AddCommand(read)
	export := &cobra.Command{Use: "export REF", Args: cobra.ExactArgs(1)}
	export.Flags().String("out", "", "Output file path")
	export.Flags().Bool("overwrite", false, "Replace an existing regular file")
	export.RunE = i.handler("artifact.export", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		path, _ := cmd.Flags().GetString("out")
		overwrite, _ := cmd.Flags().GetBool("overwrite")
		if path == "" {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "out is required", 2)
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return domain.Response{}, domain.Failure("POLICY_DENIED", "unsafe export destination", 12)
		}
		s, err := i.localStore()
		if err != nil {
			return domain.Response{}, err
		}
		if pathInsideRoot(s.Root(), absolute) {
			return domain.Response{}, domain.Failure("POLICY_DENIED", "export destination is inside the artifact store", 12)
		}
		data, _, ns, err := i.loadArtifact(ctx, s, args[0])
		if err != nil {
			return domain.Response{}, err
		}
		if err := exportArtifact(absolute, data, overwrite); err != nil {
			return domain.Response{}, err
		}
		hash := sha256.Sum256(data)
		return domain.Success("artifact.export", ns.Profile, "local", map[string]any{"path": path, "bytes": len(data), "sha256": hex.EncodeToString(hash[:])}), nil
	})
	prune := &cobra.Command{Use: "prune", Args: cobra.NoArgs}
	prune.Flags().Bool("apply", false, "Apply local cleanup")
	prune.RunE = i.handler("artifact.prune", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		apply, _ := cmd.Flags().GetBool("apply")
		s, err := i.localStore()
		if err != nil {
			return domain.Response{}, err
		}
		var data map[string]any
		if apply {
			data, err = s.Prune(ctx)
		} else {
			data, err = s.PrunePreview(ctx)
		}
		if err != nil {
			return domain.Response{}, err
		}
		return domain.Success("artifact.prune", i.v.GetString("profile"), "local", data), nil
	})
	artifact.AddCommand(export, prune)
	i.root.AddCommand(artifact)
}

func (i *invocation) loadArtifact(ctx context.Context, s *store.Store, ref string) ([]byte, domain.Meta, domain.Namespace, error) {
	profile := i.v.GetString("profile")
	local := domain.Namespace{Kind: "local", Profile: profile, SchemaVersion: domain.SchemaVersion}
	if p, err := config.Resolve(i.v, false); err == nil {
		jira := domain.Namespace{Kind: "jira", BaseURL: p.BaseURL, Profile: p.Name, SchemaVersion: domain.SchemaVersion}
		data, meta, getErr := s.Get(ctx, ref, jira)
		if getErr == nil {
			i.ns = jira
			return data, meta, jira, nil
		}
		if err := domain.ContextError(ctx.Err()); err != nil {
			return nil, domain.Meta{}, domain.Namespace{}, err
		}
		if !isInvalidReference(getErr) {
			return nil, domain.Meta{}, domain.Namespace{}, getErr
		}
	}
	data, meta, err := s.Get(ctx, ref, local)
	if contextErr := domain.ContextError(ctx.Err()); contextErr != nil {
		return nil, domain.Meta{}, domain.Namespace{}, contextErr
	}
	if err != nil {
		return nil, domain.Meta{}, domain.Namespace{}, err
	}
	i.ns = local
	return data, meta, local, nil
}

func isInvalidReference(err error) bool {
	var typed *domain.Error
	return errors.As(err, &typed) && typed.Code == "INVALID_REFERENCE"
}

func errorFitsBudget(command, profile string, err *domain.Error, budget int) bool {
	r := domain.ErrorResponse(command, profile, err)
	b, _ := json.Marshal(r)
	return len(b)+1 <= budget
}

func pathInsideRoot(root, target string) bool {
	relative, err := filepath.Rel(root, target)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func continuationInt(cont map[string]any, key string) (int, bool) {
	v, ok := cont[key]
	if !ok {
		return 0, false
	}
	n, ok := v.(int)
	return n, ok
}

func (i *invocation) artifactReadCommand(cmd *cobra.Command, ref, pointer string, offset, limit int, chars bool) string {
	parts := []string{"jiractl"}
	if cmd.Flags().Changed("config") {
		value, _ := cmd.Flags().GetString("config")
		parts = append(parts, "--config", shellArg(value))
	}
	if cmd.Flags().Changed("profile") {
		value, _ := cmd.Flags().GetString("profile")
		parts = append(parts, "--profile", shellArg(value))
	}
	parts = append(parts, "--max-bytes", strconv.Itoa(i.budget), "artifact", "read", ref)
	if pointer != "" {
		parts = append(parts, "--pointer", shellArg(pointer))
	}
	if chars {
		parts = append(parts, "--char-offset", strconv.Itoa(offset), "--char-limit", strconv.Itoa(limit))
	} else {
		parts = append(parts, "--offset", strconv.Itoa(offset), "--limit", strconv.Itoa(limit))
	}
	return strings.Join(parts, " ")
}

func (i *invocation) artifactSpillHint(cmd *cobra.Command, ref string, value any) string {
	if i.command == "change.plan" {
		return i.artifactReadCommand(cmd, ref, "/plan_ref", 0, 128, true)
	}
	if raw, err := json.Marshal(value); err == nil {
		var normalized any
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		if decoder.Decode(&normalized) == nil {
			value = normalized
		}
	}
	if object, ok := value.(map[string]any); ok {
		if _, ok := object["items"].([]any); ok {
			return i.artifactReadCommand(cmd, ref, "/items", 0, 10, false)
		}
	}
	if pointer, ok := largestStringPointer(value, ""); ok {
		return i.artifactReadCommand(cmd, ref, pointer, 0, 2000, true)
	}
	return i.artifactReadCommand(cmd, ref, "", 0, 10, false)
}

func shellArg(value string) string {
	if value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("_./:@%+=,-", r))
	}) == -1 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func largestStringPointer(value any, base string) (string, bool) {
	pointer, size := largestString(value, base)
	return pointer, size >= 0
}

func largestString(value any, base string) (string, int) {
	switch v := value.(type) {
	case string:
		return base, len(v)
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		best, bestSize := "", -1
		for _, key := range keys {
			escaped := strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
			if pointer, size := largestString(v[key], strings.TrimSuffix(base, "/")+"/"+escaped); size > bestSize {
				best, bestSize = pointer, size
			}
		}
		return best, bestSize
	case []any:
		best, bestSize := "", -1
		for n, item := range v {
			if pointer, size := largestString(item, strings.TrimSuffix(base, "/")+"/"+strconv.Itoa(n)); size > bestSize {
				best, bestSize = pointer, size
			}
		}
		return best, bestSize
	}
	return "", -1
}
