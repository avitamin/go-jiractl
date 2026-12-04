package change

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/domain"
)

type commentBaseline struct {
	IDs      []string `json:"ids"`
	Complete bool     `json:"complete"`
	Reason   string   `json:"reason,omitempty"`
}

type commentScan struct {
	Baseline commentBaseline
	Matches  []string
}

// Bound both the number of responses and the time spent on a changing collection.
func scanComments(ctx context.Context, client application.Reader, id string, wanted map[string]any, principal string, excluded map[string]bool) commentScan {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	scan := commentScan{Baseline: commentBaseline{IDs: []string{}}, Matches: []string{}}
	seen := map[string]bool{}
	offset, total := 0, -1
	for pageIndex := 0; pageIndex < 20; pageIndex++ {
		var page struct {
			StartAt, Total *int
			Comments       *[]struct {
				ID, Body   string
				Author     struct{ Key, Name string }
				Visibility any
			}
		}
		q := url.Values{"maxResults": {"50"}}
		if offset > 0 {
			q.Set("startAt", strconv.Itoa(offset))
		}
		if err := client.Read(ctx, "comments", id, q, nil, &page); err != nil {
			scan.Baseline.Reason = "read_failed:" + domain.AsError(err).Code
			return scan
		}
		if page.Comments == nil || page.Total == nil || *page.Total < 0 || page.StartAt == nil || *page.StartAt != offset || (total >= 0 && *page.Total != total) {
			scan.Baseline.Reason = "pagination_changed_or_missing"
			return scan
		}
		total = *page.Total
		comments := *page.Comments
		if len(comments) > 50 || offset+len(comments) > total {
			scan.Baseline.Reason = "unexpected_page_size"
			return scan
		}
		for _, c := range comments {
			if c.ID == "" || len(c.ID) > 255 || seen[c.ID] {
				scan.Baseline.Reason = "missing_or_duplicate_id"
				return scan
			}
			seen[c.ID] = true
			scan.Baseline.IDs = append(scan.Baseline.IDs, c.ID)
			author := "name:" + c.Author.Name
			if c.Author.Key != "" {
				author = "key:" + c.Author.Key
			}
			if wanted != nil && !excluded[c.ID] && author == principal && c.Body == str(wanted, "body") && sameVisibility(wanted["visibility"], c.Visibility) {
				scan.Matches = append(scan.Matches, c.ID)
			}
		}
		offset += len(comments)
		if offset == total {
			scan.Baseline.Complete = true
			return scan
		}
		if len(comments) == 0 {
			scan.Baseline.Reason = "empty_page"
			return scan
		}
	}
	scan.Baseline.Reason = "page_budget"
	return scan
}
