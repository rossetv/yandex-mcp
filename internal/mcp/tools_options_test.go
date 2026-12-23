package mcp

import (
	"strings"
	"testing"
)

func TestItemOptionsTellsTwoGroupsOfOneNameApartWithEveryPriceAndLimit(t *testing.T) {
	t.Parallel()
	out, got := ask[itemOptionsOut](t, newShopRig(t), "item_options", `{"store":"paper_lantern_north","item_ids":["1003","99999"]}`)
	if len(out.Items) != 1 || out.Items[0].Price.Amount != "2500.00" || len(out.NotFound) != 1 || !strings.Contains(got.said, "not on the menu") {
		t.Fatalf("%q %+v", got.said, out)
	}
	groups := out.Items[0].Groups
	if len(groups) != 3 {
		t.Fatalf("%+v", groups)
	}
	sauce, extras, more := groups[0], groups[1], groups[2]
	if sauce.Untrusted.Name != "Sauce" || more.Untrusted.Name != "Sauce" || sauce.ID != "1031" || more.ID != "1033" {
		t.Errorf("sauce groups %+v %+v", sauce, more)
	}
	if !sauce.Required || sauce.Min != 1 || sauce.Max != 1 || extras.Required || extras.Min != 0 || extras.Max != 3 {
		t.Errorf("limits %+v %+v", sauce, extras)
	}
	egg := extras.Options[0]
	if egg.ID != "1321" || egg.Adds.Amount != "200.00" || egg.MaxEach != 2 || sauce.Options[0].Adds.Amount != "0.00" {
		t.Errorf("options %+v", egg)
	}
	wantUnmarked(t, got, "Build your bowl", "Soft egg", "Peanut", "Extras")
}

func TestItemOptionsRefusesMoreThanFiveItemsAndSendsAShopBackToASearch(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	if got := r.tool(t, ann, "item_options", `{"store":"paper_lantern_north","item_ids":["1","2","3","4","5","6"]}`); !got.isError {
		t.Errorf("six items: %q", got.said)
	}
	if _, got := ask[itemOptionsOut](t, r, "item_options", `{"store":"green_crate","item_ids":["00000000-0000-4000-8000-000000005001"]}`); !strings.Contains(got.said, "search the store") {
		t.Errorf("unsearched product: %q", got.said)
	}
}
