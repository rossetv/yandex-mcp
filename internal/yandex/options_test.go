package yandex

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func optionDish(t *testing.T, id string) Item {
	t.Helper()
	c, _ := storeFake(t)
	got, err := c.ItemsByID(context.Background(), storeToken, "paper_lantern_north", []string{id}, storeAt)
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	return got[0]
}

func TestOptionGroupsOfADishAreReadAsTheMenuHasThem(t *testing.T) {
	t.Parallel()
	bowl := optionDish(t, "1003")
	if len(bowl.Groups) != 3 || bowl.Groups[0].Name != "Sauce" || bowl.Groups[2].Name != "Sauce" || bowl.Groups[0].ID == bowl.Groups[2].ID {
		t.Fatalf("%+v", bowl.Groups)
	}
	sauce, extras := bowl.Groups[0], bowl.Groups[1]
	if !sauce.Required || sauce.Min != 1 || sauce.Max != 1 || extras.Required || extras.Max != 3 {
		t.Errorf("%+v %+v", sauce, extras)
	}
	if egg := extras.Options[0]; egg.ID != "1321" || egg.Price != (Money{20000, "KZT"}) || egg.MaxEach != 2 {
		t.Errorf("%+v", egg)
	}
	if cutlery := optionDish(t, "1005").Groups[1]; cutlery.Required || cutlery.Min != 0 || cutlery.Max != 0 {
		t.Errorf("a group with no limits: %+v", cutlery)
	}
}

func TestOptionsThatCannotBeTakenAreLeftOut(t *testing.T) {
	t.Parallel()
	groups, err := readGroups(rawList(t, `[{"id":1,"name":"g","required":true,"options":[
		{"id":2,"name":"gone","price":0,"available":false},
		{"id":3,"name":"no price"}, {"id":null,"price":0}, null,
		{"id":4,"name":"kept","price":300,"decimalPrice":"300","promoPrice":250,"decimalPromoPrice":"250"}]},
		{"id":null,"name":"unreadable and optional"}]`), "KZT")
	if err != nil || len(groups) != 1 || len(groups[0].Options) != 1 || groups[0].Min != 1 {
		t.Fatalf("%+v %v", groups, err)
	}
	if got := groups[0].Options[0]; got.ID != "4" || got.Price.Amount != 25000 || got.MaxEach != 1 {
		t.Errorf("%+v", got)
	}
}

func TestPicksThatTheDishAllowsAreAccepted(t *testing.T) {
	t.Parallel()
	for id, picks := range map[string]Picks{
		"1001": nil,
		"1002": {{"1021", "1211", 1}, {"1022", "1223", 1}, {"1023", "1231", 1}},
		"1003": {{"1031", "1311", 1}, {"1032", "1321", 2}, {"1032", "1322", 1}},
		"1004": {{"1041", "1411", 1}, {"1041", "1411", 1}},
		"1005": {{"1051", "1511", 1}, {"1052", "1521", 1}, {"1052", "1522", 1}},
	} {
		if err := CheckPicks(optionDish(t, id), picks); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestPicksThatTheDishDoesNotAllowAreRefusedNamingTheGroup(t *testing.T) {
	t.Parallel()
	bowl, dumplings := optionDish(t, "1003"), optionDish(t, "1004")
	for name, tc := range map[string]struct {
		item  Item
		picks Picks
		says  []string
	}{
		"required group missing": {bowl, nil, []string{`"Sauce" (id 1031)`, "exactly 1", `"Peanut"`}},
		"too many in a group":    {bowl, Picks{{"1031", "1311", 1}, {"1031", "1312", 1}}, []string{"1031", "2 chosen"}},
		"too few in a group":     {dumplings, Picks{{"1041", "1411", 1}}, []string{"1041", "exactly 2", "up to 2 times"}},
		"over one option's own":  {bowl, Picks{{"1031", "1311", 1}, {"1032", "1321", 3}}, []string{"1321", "at most 2"}},
		"one option twice over":  {bowl, Picks{{"1031", "1311", 1}, {"1031", "1311", 1}}, []string{"1031", "at most 1"}},
		"unknown group":          {bowl, Picks{{"1031", "1311", 1}, {"9", "1311", 1}}, []string{`no option group with id "9"`}},
		"unknown option":         {bowl, Picks{{"1031", "1331", 1}}, []string{`"1331"`, "1031"}},
		"a negative count":       {bowl, Picks{{"1031", "1311", 2}, {"1031", "1311", -1}}, []string{"negative"}},
	} {
		err := CheckPicks(tc.item, tc.picks)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		for _, s := range tc.says {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: %v lacks %s", name, err, s)
			}
		}
	}
}

func TestPicksOverAGroupsMostAreRefused(t *testing.T) {
	t.Parallel()
	item := Item{Name: "d", Groups: []OptionGroup{{ID: "g", Name: "Toppings", Max: 2, Options: []Option{
		{ID: "a", MaxEach: 1}, {ID: "b", MaxEach: 1}, {ID: "c", MaxEach: 1}}}}}
	if err := CheckPicks(item, Picks{{"g", "a", 1}, {"g", "b", 1}, {"g", "c", 1}}); err == nil || !strings.Contains(err.Error(), "at most 2") {
		t.Fatal(err)
	}
}

func rawList(t *testing.T, s string) []json.RawMessage {
	t.Helper()
	var out []json.RawMessage
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatal(err)
	}
	return out
}
