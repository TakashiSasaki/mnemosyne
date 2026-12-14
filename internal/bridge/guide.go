package bridge

import (
	"context"
	_ "embed"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mnemosyneUsageGuideURI = "mnemosyne://guide/usage"

//go:embed guide.md
var mnemosyneUsageGuideMarkdown string

func (b *Bridge) registerGuideResource() {
	b.server.AddResource(&mcp.Resource{
		URI:         mnemosyneUsageGuideURI,
		Name:        "mnemosyne-usage-guide",
		Title:       "Mnemosyne Memory Usage Guide",
		Description: "Operational guide for this unified Mnemosyne server: shared default bank policy, memory inflow routes, full-text recall, and agent attribution rules.",
		MIMEType:    "text/markdown",
		Size:        int64(len(mnemosyneUsageGuideMarkdown)),
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      mnemosyneUsageGuideURI,
					MIMEType: "text/markdown",
					Text:     mnemosyneUsageGuideMarkdown,
				},
			},
		}, nil
	})
}
