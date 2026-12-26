package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/y0anfa/rhino/internal/logger"
	"github.com/y0anfa/rhino/internal/mcp"
	"go.uber.org/zap"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Serve workflows to AI assistants over MCP",
	Long: `Serve Rhino over the Model Context Protocol on stdin and stdout, so that assistants
such as Claude Code can discover and run workflows. It is meant to be started by
the assistant, not by hand. Logs go to stderr.

Assistants start it from any directory: set RHINO_CONFIG and RHINO_WORKFLOWS_DIR
to absolute paths. Anyone connected can run every workflow, including shell tasks.`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		// A client that is gone has closed our stdout and stderr. By default the
		// next log line would then kill the process, leaving its runs recorded as
		// running. Notify rather than Ignore, which shell tasks would inherit.
		signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

		if err := mcp.NewServer(version).Serve(ctx, &sdk.StdioTransport{}); err != nil {
			logger.Fatal("mcp server failed", zap.Error(err))
		}
	},
}

func init() {
	rootCmd.AddCommand(mcpCmd)
}
