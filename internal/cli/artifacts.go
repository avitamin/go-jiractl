package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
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
		ns := i.offlineNamespace()
		data, meta, err := s.Get(ctx, args[0], ns)
		if err != nil {
			return domain.Response{}, err
		}
		for {
			value, cont, err := application.SelectJSON(data, pointer, offset, limit, chars)
			if err != nil {
				return domain.Response{}, err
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
			b, _ := json.Marshal(r)
			if len(b)+1 <= i.budget {
				return r, nil
			}
			if items, ok := value.([]any); ok && len(items) > 1 {
				limit = len(items) - 1
				continue
			}
			if chars && limit > 1 {
				limit = max(1, limit/2)
				continue
			}
			if !chars {
				f := domain.Failure("OUTPUT_BUDGET_EXCEEDED", "requested artifact value exceeds output budget", 7)
				base := pointer
				if items, ok := value.([]any); ok && len(items) == 1 {
					base = strings.TrimSuffix(pointer, "/") + "/" + strconv.Itoa(offset)
					value = items[0]
				}
				if target, ok := largestStringPointer(value, base); ok {
					f.Recovery = map[string]any{"hint": i.artifactReadCommand(cmd, args[0], target, 0, 2000, true)}
				} else {
					f.Recovery = map[string]any{"hint": "increase --max-bytes up to 32768 or select a narrower JSON pointer"}
				}
				return domain.Response{}, f
			}
			return domain.Response{}, domain.Failure("STORAGE_ERROR", "artifact metadata exceeds output budget", 11)
		}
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
		ns := i.offlineNamespace()
		data, _, err := s.Get(ctx, args[0], ns)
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
