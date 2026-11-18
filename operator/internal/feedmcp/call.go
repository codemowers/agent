// Package feedmcp shares feed reads between worker and public MCP transports.
package feedmcp

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	agentsv1alpha1 "github.com/codemowers/agent/operator/api/v1alpha1"
	"github.com/codemowers/agent/operator/internal/mcpserver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var mcpText = mcpserver.Text

// Tools lists the feed tools; the public transport adds a namespace argument.
func Tools(namespaced bool) []map[string]any {
	scope, required := map[string]any{}, []string(nil)
	if namespaced {
		scope["namespace"] = map[string]any{"type": "string", "minLength": 1, "description": "Namespace whose Feeds to read"}
		required = []string{"namespace"}
	}
	items := map[string]any{
		"feed":  map[string]any{"type": "string", "description": "Feed name; omit for all feeds"},
		"since": map[string]any{"type": "string", "format": "date-time", "description": "Only items first seen after this time, such as the time in a wake or your last cut-off"},
		"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "Default 50"}}
	for name, value := range scope {
		items[name] = value
	}
	return []map[string]any{
		mcpserver.Tool("list_feeds", "List public feeds with their last poll and change times", scope, required...),
		mcpserver.Tool("list_feed_items", "List recent feed items, newest first by the time the crawler first saw them", items, required...),
	}
}

func Call(ctx context.Context, reader client.Reader, namespace, name string, raw json.RawMessage) map[string]any {
	var feeds agentsv1alpha1.FeedList
	if err := reader.List(ctx, &feeds, client.InNamespace(namespace)); err != nil {
		return mcpText("Feed inventory unavailable", true)
	}
	switch name {
	case "list_feeds":
		list := make([]map[string]any, 0, len(feeds.Items))
		for _, feed := range feeds.Items {
			entry := map[string]any{"name": feed.Name, "url": feed.Spec.URL, "items": len(feed.Status.Items),
				"lastPolledAt": feed.Status.LastPolledAt, "lastChangedAt": feed.Status.LastChangedAt}
			for _, condition := range feed.Status.Conditions {
				if condition.Type == "Ready" && condition.Status != metav1.ConditionTrue {
					entry["error"] = condition.Message
				}
			}
			list = append(list, entry)
		}
		return mcpText(list, false)
	case "list_feed_items":
		var args struct {
			Feed  string `json:"feed"`
			Since string `json:"since"`
			Limit int    `json:"limit"`
		}
		if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
			return mcpText("Invalid arguments", true)
		}
		var since time.Time
		if args.Since != "" {
			parsed, err := time.Parse(time.RFC3339, args.Since)
			if err != nil {
				return mcpText("since must be an RFC 3339 time", true)
			}
			since = parsed
		}
		if args.Limit < 1 || args.Limit > 200 {
			args.Limit = 50
		}
		type entry struct {
			Feed      string       `json:"feed"`
			Title     string       `json:"title,omitempty"`
			Link      string       `json:"link,omitempty"`
			Published *metav1.Time `json:"published,omitempty"`
			FirstSeen metav1.Time  `json:"firstSeen"`
		}
		var items []entry
		found := args.Feed == ""
		for _, feed := range feeds.Items {
			if args.Feed != "" && feed.Name != args.Feed {
				continue
			}
			found = true
			for _, item := range feed.Status.Items {
				if item.FirstSeen.After(since) {
					items = append(items, entry{Feed: feed.Name, Title: item.Title, Link: item.Link, Published: item.Published, FirstSeen: item.FirstSeen})
				}
			}
		}
		if !found {
			return mcpText("No feed named "+args.Feed+" in this namespace", true)
		}
		sort.SliceStable(items, func(i, j int) bool { return items[i].FirstSeen.After(items[j].FirstSeen.Time) })
		if len(items) > args.Limit {
			items = items[:args.Limit]
		}
		if items == nil {
			items = []entry{}
		}
		return mcpText(items, false)
	}
	return mcpText("Unknown tool "+name, true)
}
