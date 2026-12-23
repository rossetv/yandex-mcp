//go:build unported

package mcp

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/images"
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

// timedPictures records the deadline a fetch was given.
type timedPictures struct {
	Pictures
	deadline *time.Time
}

func (p timedPictures) Fetch(ctx context.Context, u string) (images.Image, error) {
	*p.deadline, _ = ctx.Deadline()
	return p.Pictures.Fetch(ctx, u)
}

// The picture tool is registered by hand, so it does not get the limit the other tools share.
func TestPictureCallHasATimeLimit(t *testing.T) {
	t.Parallel()
	var deadline time.Time
	d := catalogDeps(t, linked(), nil)
	d.Pictures = timedPictures{testPictures, &deadline}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_item_images",` +
		`"arguments":{"store":"northside-market","item_ids":["` + catApple + `"]}}}`
	code, said := call(t, handler(d, []func(*registry){registerCatalog}), proof(t, "ann@example.test", access.MCP), body)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, said)
	}
	if deadline.IsZero() || time.Until(deadline) > callTimeout {
		t.Fatalf("deadline %v, answer %s", deadline, said)
	}
}
