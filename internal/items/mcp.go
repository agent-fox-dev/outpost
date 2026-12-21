package items

import (
	"net/http"

	"github.com/agent-fox-dev/outpost/internal/mcp"
)

// The tools of the work items, each one REST operation called with the
// caller's token, which the route checks: items:write to create,
// items:read to read.
func init() {
	mcp.MustRegister(mcp.Tool{
		Name: "create_item",
		Description: "Create a work item on a workspace, of kind feature, defect or change, from exactly one source: " +
			"title and text, an issue of the workspace's hub, or a package active on its default branch. " +
			"It is planned at once unless plan is false.",
		InputSchema: mcp.Object(map[string]mcp.Property{
			"workspace":     {Type: mcp.String, Description: "The workspace's id or name.", Required: true},
			"kind":          {Type: mcp.String, Description: "feature, defect or change.", Required: true},
			"title":         {Type: mcp.String, Description: "The item's title, 1 to 200 characters, with text."},
			"text":          {Type: mcp.String, Description: "What the item asks for, 1 to 100000 characters."},
			"issue":         {Type: mcp.Integer, Description: "The number of an issue of the workspace's hub, in place of title and text."},
			"package":       {Type: mcp.String, Description: "The number of a package active on the default branch, in place of title and text."},
			"plan":          {Type: mcp.Boolean, Description: "Whether planning starts at once; true by default."},
			"plan_approval": {Type: mcp.Boolean, Description: "Whether the plan waits for the owner's decision; true by default."},
		}),
		Method: http.MethodPost, Path: "/items",
	})
	mcp.MustRegister(mcp.Tool{
		Name: "list_items", Description: "List the work items, newest first, filtered by every argument given.",
		InputSchema: mcp.Object(map[string]mcp.Property{
			"state":     {Type: mcp.String, Description: "An item state, such as new, planning or ready."},
			"workspace": {Type: mcp.String, Description: "A workspace's id or name."},
			"mine":      {Type: mcp.Boolean, Description: "Only the caller's items."},
		}),
		Method: http.MethodGet, Path: "/items",
	})
	mcp.MustRegister(mcp.Tool{
		Name: "get_item", Description: "Read a work item by its number.",
		InputSchema: mcp.Object(map[string]mcp.Property{
			"number": {Type: mcp.Integer, Description: "The item's number.", Required: true},
		}),
		Method: http.MethodGet, Path: "/items/{number}",
	})
}
