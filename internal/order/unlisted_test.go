//go:build unported

package order

import (
	"context"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

func TestARefusalNamesTheLineTheStoreNoLongerSells(t *testing.T) {
	t.Parallel()
	const gone = "8d3adf81d8bd50a1bfaf646f"
	f := happy()
	f.bill.Priced, f.bill.Unlisted = false, true
	f.bill.UnlistedLines = []wolt.BasketItem{{ID: gone, Name: "Bananas"}}
	p, _ := prep(f)
	_, err := p.Prepare(context.Background(), "acc", venue)
	r, ok := IsRefusal(err)
	if !ok || !strings.Contains(r.Error(), gone) || strings.Contains(r.Error(), "Bananas") || !strings.Contains(r.Error(), "view_baskets") {
		t.Fatalf("err = %v", err)
	}
}
