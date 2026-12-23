package yandex

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var errBadGroup = errors.New("yandex: a required choice could not be read")

// readGroups reads an item's option groups. An option or an optional group that cannot be read is
// left out; a required group that cannot be is an error, since the item could not be ordered right.
func readGroups(raws []json.RawMessage, cur string) ([]OptionGroup, error) {
	var groups []OptionGroup
	for _, raw := range raws {
		var g struct {
			ID       looseNumber       `json:"id"`
			Name     string            `json:"name"`
			Required bool              `json:"required"`
			Min      int               `json:"minSelected"`
			Max      int               `json:"maxSelected"`
			Options  []json.RawMessage `json:"options"`
		}
		err := json.Unmarshal(raw, &g)
		required := g.Required || g.Min > 0
		if err != nil || g.ID == "" {
			// g holds what could be read of the group.
			if required {
				return nil, errBadGroup
			}
			continue
		}
		group := OptionGroup{ID: string(g.ID), Name: g.Name, Required: required, Min: max(g.Min, 0), Max: max(g.Max, 0)}
		if required {
			group.Min = max(group.Min, 1)
		}
		eachOf(g.Options, func(o struct {
			ID                looseNumber `json:"id"`
			Name              string      `json:"name"`
			Price             looseNumber `json:"price"`
			DecimalPrice      looseNumber `json:"decimalPrice"`
			PromoPrice        looseNumber `json:"promoPrice"`
			DecimalPromoPrice looseNumber `json:"decimalPromoPrice"`
			Multiplier        int         `json:"multiplier"`
			Available         *bool       `json:"available"`
		}) {
			ordinary, promo := o.DecimalPrice, o.DecimalPromoPrice
			if ordinary == "" {
				ordinary = o.Price
			}
			if promo == "" {
				promo = o.PromoPrice
			}
			price, _, err := prices(ordinary, promo, cur)
			if err != nil || o.ID == "" || o.Available != nil && !*o.Available {
				return
			}
			group.Options = append(group.Options, Option{ID: string(o.ID), Name: o.Name, Price: price, MaxEach: max(o.Multiplier, 1)})
		})
		groups = append(groups, group)
	}
	return groups, nil
}

// wanted words how many a group takes.
func (g OptionGroup) wanted() string {
	switch {
	case g.Max == 0 && g.Min == 0:
		return "any number"
	case g.Max == 0:
		return fmt.Sprintf("at least %d", g.Min)
	case g.Min == g.Max:
		return fmt.Sprintf("exactly %d", g.Min)
	case g.Min == 0:
		return fmt.Sprintf("at most %d", g.Max)
	}
	return fmt.Sprintf("%d to %d", g.Min, g.Max)
}

// describe names a group and everything it takes. Names may repeat, so the ids are given too.
func (g OptionGroup) describe() string {
	options := make([]string, len(g.Options))
	for i, o := range g.Options {
		options[i] = fmt.Sprintf("%s %q", o.ID, o.Name)
		if o.MaxEach > 1 {
			options[i] += fmt.Sprintf(" (up to %d times)", o.MaxEach)
		}
	}
	return fmt.Sprintf("group %q (id %s) takes %s of: %s", g.Name, g.ID, g.wanted(), strings.Join(options, ", "))
}

// CheckPicks checks choices against an item as today's menu has it. The error names the group and
// what it needs.
func CheckPicks(item Item, picks Picks) error {
	if slices.ContainsFunc(picks, func(p Pick) bool { return p.Count < 0 }) {
		return errors.New("an option cannot be taken a negative number of times")
	}
	taken := map[string]int{}
	for _, p := range picks.Canonical() {
		i := slices.IndexFunc(item.Groups, func(g OptionGroup) bool { return g.ID == p.GroupID })
		if i < 0 {
			return fmt.Errorf("%q has no option group with id %q", item.Name, p.GroupID)
		}
		g := item.Groups[i]
		j := slices.IndexFunc(g.Options, func(o Option) bool { return o.ID == p.OptionID })
		if j < 0 {
			return fmt.Errorf("%q: no option %q can be taken today; %s", item.Name, p.OptionID, g.describe())
		}
		if o := g.Options[j]; p.Count > o.MaxEach {
			return fmt.Errorf("%q: option %s %q can be taken at most %d times; %s", item.Name, o.ID, o.Name, o.MaxEach, g.describe())
		}
		taken[g.ID] += p.Count
	}
	for _, g := range item.Groups {
		n := taken[g.ID]
		if n < g.Min || g.Max > 0 && n > g.Max {
			return fmt.Errorf("%q: %d chosen where %s", item.Name, n, g.describe())
		}
	}
	return nil
}
