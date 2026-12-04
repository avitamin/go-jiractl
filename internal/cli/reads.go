package cli

import (
	"context"

	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/spf13/cobra"
)

func projectionFlags(cmd *cobra.Command) {
	cmd.Flags().String("preset", "brief", "brief or analysis")
	cmd.Flags().String("fields", "", "Normalized field names")
	cmd.MarkFlagsMutuallyExclusive("preset", "fields")
}

func projection(cmd *cobra.Command) ([]string, error) {
	preset, _ := cmd.Flags().GetString("preset")
	fields, _ := cmd.Flags().GetString("fields")
	if cmd.Flags().Changed("fields") && fields == "" {
		return nil, domain.Failure("VALIDATION_FAILED", "fields must not be empty", 2)
	}
	return application.Fields(preset, fields)
}

func (i *invocation) registerReads() {
	issue := &cobra.Command{Use: "issue", Short: "Read one issue or one issue section"}
	get := &cobra.Command{Use: "get KEY_OR_ID", Args: cobra.ExactArgs(1)}
	projectionFlags(get)
	get.RunE = i.handler("issue.get", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		fields, err := projection(cmd)
		if err != nil {
			return domain.Response{}, err
		}
		s, err := i.live(ctx)
		if err != nil {
			return domain.Response{}, err
		}
		return s.Get(ctx, args[0], fields)
	})
	section := &cobra.Command{Use: "section KEY_OR_ID SECTION", Args: cobra.ExactArgs(2)}
	section.Flags().Int("limit", 20, "Collection page limit")
	section.Flags().String("cursor", "", "Continuation reference")
	section.RunE = i.handler("issue.section", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		limit, _ := cmd.Flags().GetInt("limit")
		cursor, _ := cmd.Flags().GetString("cursor")
		if limit < 1 || limit > 100 || (cursor != "" && cmd.Flags().Changed("limit")) {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "invalid section pagination", 2)
		}
		if args[1] == "description" && (cmd.Flags().Changed("limit") || cursor != "") {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "description is not a collection", 2)
		}
		s, err := i.live(ctx)
		if err != nil {
			return domain.Response{}, err
		}
		return s.Section(ctx, args[0], args[1], limit, cursor)
	})
	issue.AddCommand(get, section)
	i.root.AddCommand(issue)
	issues := &cobra.Command{Use: "issues", Short: "Search issues"}
	search := &cobra.Command{Use: "search", Args: cobra.NoArgs}
	projectionFlags(search)
	search.Flags().String("jql", "", "JQL query")
	search.Flags().String("jql-file", "", "UTF-8 query file")
	search.Flags().String("cursor", "", "Continuation reference")
	search.Flags().Int("limit", 25, "Page limit (1..100)")
	search.MarkFlagsMutuallyExclusive("jql", "jql-file", "cursor")
	search.RunE = i.handler("issues.search", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		query, _ := cmd.Flags().GetString("jql")
		file, _ := cmd.Flags().GetString("jql-file")
		cursor, _ := cmd.Flags().GetString("cursor")
		limit, _ := cmd.Flags().GetInt("limit")
		if limit < 1 || limit > 100 {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "invalid search limit", 2)
		}
		if cursor != "" && (cmd.Flags().Changed("fields") || cmd.Flags().Changed("preset") || cmd.Flags().Changed("limit")) {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "cursor cannot change query projection or limit", 2)
		}
		if file != "" {
			var err error
			query, err = readText(file)
			if err != nil {
				return domain.Response{}, err
			}
		}
		if cursor == "" && query == "" {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "query or cursor is required", 2)
		}
		fields, err := projection(cmd)
		if err != nil {
			return domain.Response{}, err
		}
		s, err := i.live(ctx)
		if err != nil {
			return domain.Response{}, err
		}
		return s.Search(ctx, query, fields, limit, cursor)
	})
	issues.AddCommand(search)
	i.root.AddCommand(issues)
	fields := &cobra.Command{Use: "fields", Short: "Search Jira fields"}
	fs := &cobra.Command{Use: "search", Args: cobra.NoArgs}
	fs.Flags().String("query", "", "Field name or ID substring")
	fs.Flags().Int("limit", 25, "Page limit")
	fs.Flags().String("cursor", "", "Continuation reference")
	fs.RunE = i.handler("fields.search", func(ctx context.Context, cmd *cobra.Command, args []string) (domain.Response, error) {
		q, _ := cmd.Flags().GetString("query")
		limit, _ := cmd.Flags().GetInt("limit")
		cursor, _ := cmd.Flags().GetString("cursor")
		if limit < 1 || limit > 100 || (cursor != "" && (cmd.Flags().Changed("query") || cmd.Flags().Changed("limit"))) {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "invalid field pagination", 2)
		}
		s, err := i.live(ctx)
		if err != nil {
			return domain.Response{}, err
		}
		return s.FieldSearch(ctx, q, limit, cursor)
	})
	fields.AddCommand(fs)
	i.root.AddCommand(fields)
}
