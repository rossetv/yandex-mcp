package mcp

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
)

func TestEveryToolCallHasATimeLimit(t *testing.T) {
	t.Parallel()
	var deadline time.Time
	h := handler(newDeps(t, &accountsFake{}), []func(*registry){func(r *registry) {
		readTool(r, "whoami", "test", func(ctx context.Context, _ *Call, _ struct{}) (any, string, error) {
			deadline, _ = ctx.Deadline()
			return nil, "ok", nil
		})
	}})
	if code, _ := call(t, h, proof(t, "ann@example.test", access.MCP), callWhoami); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if deadline.IsZero() || time.Until(deadline) > callTimeout {
		t.Fatalf("deadline %v", deadline)
	}
}
