package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func (e *env) choose(t *testing.T) {
	t.Helper()
	if err := e.s.ChooseAddress(context.Background(), person, "101"); err != nil {
		t.Fatal(err)
	}
}

// goods writes a line's choices and quantity.
func goods(picks yandex.Picks, qty int) string {
	var ids []string
	for _, p := range picks {
		ids = append(ids, p.OptionID)
	}
	return fmt.Sprintf("%dx%s", qty, strings.Join(ids, "+"))
}

var (
	pSoy  = yandex.Picks{soy}
	pNut  = yandex.Picks{penut}
	pNori = yandex.Picks{soy, nori}
)

// three seeds lines of one dish, A, B and C, holding 1, 2 and 3, and gives their ids.
func (e *env) three(t *testing.T, count int) []string {
	t.Helper()
	var ids []string
	for i, picks := range []yandex.Picks{pSoy, pNut, pNori}[:count] {
		out := e.update(t, noodles, Line{ItemID: bowl, Quantity: n(i + 1), Options: picks})
		ids = append(ids, out.Outcomes[0].Line)
	}
	return ids
}

// held gives the goods of each line of the basket, the named lines first and "" for one that is gone.
func (e *env) held(t *testing.T, ids []string) []string {
	t.Helper()
	out := make([]string, len(ids))
	for _, l := range e.lines(t, person, noodles) {
		if i := slices.Index(ids, l.ID); i >= 0 {
			out[i] = goods(l.Picks, l.Quantity)
		} else {
			out = append(out, goods(l.Picks, l.Quantity))
		}
	}
	return out
}

func shown(o Outcome) string {
	b, _ := json.Marshal(o.Quantity)
	return string(b)
}

func results(out Updated) []Result {
	var r []Result
	for _, o := range out.Outcomes {
		r = append(r, o.Result)
	}
	return r
}

func TestLinesThatMeetInOneCallEndAsAskedTogether(t *testing.T) {
	for name, c := range map[string]struct {
		lines int
		req   func(id []string) []Line
		want  []string
		done  []Result
	}{
		"one takes the other's choices, and the other goes": {2, func(id []string) []Line {
			return []Line{{Line: id[0], Options: pNut}, {Line: id[1], Quantity: n(0)}}
		}, []string{"1x1312", ""}, []Result{Changed, Removed}},
		"the removal named first": {2, func(id []string) []Line {
			return []Line{{Line: id[1], Quantity: n(0)}, {Line: id[0], Options: pNut}}
		}, []string{"1x1312", ""}, []Result{Removed, Changed}},
		"one takes the other's choices while the other is raised": {2, func(id []string) []Line {
			return []Line{{Line: id[0], Options: pNut}, {Line: id[1], Quantity: n(5)}}
		}, []string{"1x1312", "5x1312"}, []Result{Changed, Changed}},
		"a swap": {2, func(id []string) []Line {
			return []Line{{Line: id[0], Options: pNut}, {Line: id[1], Options: pSoy}}
		}, []string{"1x1312", "2x1311"}, []Result{Changed, Changed}},
		"a ring": {3, func(id []string) []Line {
			return []Line{{Line: id[0], Options: pNut}, {Line: id[1], Options: pNori}, {Line: id[2], Options: pSoy}}
		}, []string{"1x1312", "2x1311+1322", "3x1311"}, []Result{Changed, Changed, Changed}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.three(t, c.lines)
			out := e.update(t, noodles, c.req(id)...)
			if got := results(out); !slices.Equal(got, c.done) {
				t.Errorf("%v, want %v: %+v", got, c.done, out.Outcomes)
			}
			if got := e.held(t, id); !slices.Equal(got, c.want) {
				t.Errorf("basket %q, want %q", got, c.want)
			}
		})
	}
}

// failWrite answers the nth basket write with status, after letting Yandex act on it when applied is set.
func (e *env) failWrite(nth, status int, applied bool) {
	seen := 0
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "PUT" && r.Method != "DELETE" {
			return false
		}
		if seen++; seen != nth {
			return false
		}
		if applied {
			e.dev.ServeHTTP(httptest.NewRecorder(), r)
		}
		w.WriteHeader(status)
		return true
	})
}

func TestAFailureWithinASwapLosesNothing(t *testing.T) {
	old, asked := []string{"1x1311", "2x1312"}, []string{"1x1312", "2x1311"}
	for _, status := range []int{400, 500, 401} {
		for _, applied := range []bool{false, true} {
			for nth := 1; nth <= 2; nth++ {
				if status == 400 && applied {
					continue
				}
				t.Run(fmt.Sprint(status, applied, nth), func(t *testing.T) {
					t.Parallel()
					e := newEnv(t)
					id := e.three(t, 2)
					e.failWrite(nth, status, applied)
					out, err := Update(context.Background(), e.s, person, noodles, at,
						[]Line{{Line: id[0], Options: pNut}, {Line: id[1], Options: pSoy}})
					if (err != nil) != (status == 401) {
						t.Fatal(err)
					}
					e.on(nil)
					got := e.held(t, id)
					for i, o := range out.Outcomes {
						switch {
						case len(got) != 2 || got[i] != old[i] && got[i] != asked[i]:
							t.Fatalf("basket %q", got)
						case got[i] == asked[i] && o.Result != Changed:
							t.Errorf("line %d is made and said %s: %s", i+1, o.Result, o.Reason)
						case got[i] == old[i] && o.Result == Changed:
							t.Errorf("line %d is not made and said changed", i+1)
						case status == 401 && i == nth-1 && got[i] == old[i] && o.Result != Unclear:
							t.Errorf("the refused write is said %s", o.Result)
						}
					}
				})
			}
		}
	}
}

func TestContradictingRequestsAreRefusedBeforeAnythingIsSent(t *testing.T) {
	for name, req := range map[string]func(id []string) []Line{
		"a line twice": func(id []string) []Line {
			return []Line{{Line: id[0], Quantity: n(4)}, {Line: id[0], Quantity: n(0)}}
		},
		"a line and its own item": func(id []string) []Line {
			return []Line{{Line: id[0], Quantity: n(4)}, {ItemID: bowl, Options: pSoy, Quantity: n(0)}}
		},
		"a line made into what an item asks for": func(id []string) []Line {
			return []Line{{Line: id[0], Options: pNori}, {ItemID: bowl, Options: pNori, Quantity: n(5)}}
		},
		"the same new item twice": func([]string) []Line {
			return []Line{{ItemID: tea}, {ItemID: tea, Quantity: n(3)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.three(t, 2)
			before := len(e.writes(0))
			out := e.update(t, noodles, req(id)...)
			for _, o := range out.Outcomes {
				if o.Result != Refused || !strings.Contains(o.Reason, "1 and 2") {
					t.Error(o.Result, o.Reason)
				}
			}
			if got := e.writes(before); len(got) != 0 {
				t.Error("sent:", got)
			}
		})
	}
}

func TestAnOutcomeSaysWhatTheBasketHolds(t *testing.T) {
	t.Run("a change by item that Yandex refuses", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.update(t, noodles, Line{ItemID: tea, Quantity: n(2)})
		e.once("PUT", "/api/v1/cart/", 400, false)
		got := e.update(t, noodles, Line{ItemID: tea, Quantity: n(9)}).Outcomes[0]
		if got.Line == "" || shown(got) != "2" {
			t.Errorf("line %q holds %s", got.Line, shown(got))
		}
	})
	t.Run("a refusal over choices of a dish the basket holds", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.update(t, noodles, Line{ItemID: bowl, Quantity: n(2), Options: pSoy})
		if got := e.update(t, noodles, Line{ItemID: bowl}).Outcomes[0]; shown(got) != "2" {
			t.Error("one line:", shown(got))
		}
		e.update(t, noodles, Line{ItemID: bowl, Options: pNut})
		if got := e.update(t, noodles, Line{ItemID: bowl}).Outcomes[0]; shown(got) != "null" {
			t.Error("two lines:", shown(got))
		}
	})
	t.Run("an unclear change keeps what the line held", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.update(t, noodles, Line{ItemID: tea, Quantity: n(3)})
		e.once("PUT", "/api/v1/cart/", http.StatusInternalServerError, false)
		got := e.update(t, noodles, Line{ItemID: tea, Quantity: n(1)}).Outcomes[0]
		if got.Result != Unclear || got.Was == nil || *got.Was != 3 {
			t.Errorf("%+v", got)
		}
	})
	t.Run("a basket that cannot be read afterwards", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		sent := false
		e.on(func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == "POST" && r.URL.Path == "/api/v1/cart":
				sent = true
				w.WriteHeader(http.StatusInternalServerError)
			case sent && strings.HasSuffix(r.URL.Path, "full-carts"):
				w.WriteHeader(http.StatusInternalServerError)
			default:
				return false
			}
			return true
		})
		got := e.update(t, noodles, Line{ItemID: tea}).Outcomes[0]
		if got.Result != Unclear || shown(got) != "null" {
			t.Error(got.Result, shown(got))
		}
	})
}

func TestAWriteRefusedByAnEndedSignInIsUnclear(t *testing.T) {
	e := newEnv(t)
	id := e.three(t, 1)
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "DELETE" {
			return false
		}
		e.dev.AgeOut(devyandex.SessionA)
		w.WriteHeader(http.StatusUnauthorized)
		return true
	})
	out, err := Update(context.Background(), e.s, person, noodles, at, []Line{{Line: id[0], Quantity: n(0)}})
	// The empty basket an ended sign-in reads is no proof that the line went.
	if !errors.Is(err, accounts.ErrExpired) || out.Outcomes[0].Result != Unclear || shown(out.Outcomes[0]) != "null" || out.Bill != nil {
		t.Fatal(err, out.Outcomes, out.Bill)
	}
}

func TestEmptyingWithARefusedCookie(t *testing.T) {
	for name, c := range map[string]struct {
		applied, aged, emptied bool
		reason                 string
	}{
		"and the basket gone":      {true, false, true, ""},
		"and the basket as it was": {false, false, false, emptyUnsure},
		"that has ended":           {false, true, false, emptyUnsure},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.update(t, noodles, Line{ItemID: tea})
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != "DELETE" {
					return false
				}
				if c.applied {
					e.dev.ServeHTTP(httptest.NewRecorder(), r)
				}
				if c.aged {
					e.dev.AgeOut(devyandex.SessionA)
				}
				w.WriteHeader(http.StatusUnauthorized)
				return true
			})
			got, err := Empty(context.Background(), e.s, person, at, []string{noodles}, false)
			if err == nil || len(got) != 1 || got[0].Emptied != c.emptied || got[0].Reason != c.reason {
				t.Fatal(got, err)
			}
		})
	}
}

// saved answers the address list alone.
type saved struct {
	Sessions
	accounts.AddressChoices
}

func (s saved) Addresses(context.Context, string) (accounts.AddressChoices, error) {
	return s.AddressChoices, nil
}

func TestSeveralAddressesWithNoneChosenAreNotGuessedBetween(t *testing.T) {
	home, work := yandex.Address{ID: "1"}, yandex.Address{ID: "2"}
	for name, c := range map[string]struct {
		saved  []yandex.Address
		chosen string
		want   string
		err    error
	}{
		"none saved":             {nil, "", "", ErrNoAddress},
		"the only one":           {[]yandex.Address{home}, "", "1", nil},
		"the chosen one":         {[]yandex.Address{home, work}, "2", "2", nil},
		"several, none chosen":   {[]yandex.Address{home, work}, "", "", ErrChooseAddress},
		"the chosen one is gone": {[]yandex.Address{home, work}, "9", "", ErrChooseAddress},
		"gone with one left":     {[]yandex.Address{home}, "9", "", ErrChooseAddress},
		"gone with none left":    {nil, "9", "", ErrNoAddress},
	} {
		got, err := DeliveryAddress(context.Background(),
			saved{AddressChoices: accounts.AddressChoices{Addresses: c.saved, ChosenID: c.chosen}}, person)
		if got.ID != c.want || !errors.Is(err, c.err) {
			t.Errorf("%s: %q %v", name, got.ID, err)
		}
	}
}

func TestCardsAreNotReadForAGuessedAddress(t *testing.T) {
	e := newEnv(t)
	e.update(t, noodles, Line{ItemID: tea})
	if _, err := Cards(e.s, person)(context.Background(), "Session_id="+devyandex.SessionA); !errors.Is(err, ErrChooseAddress) {
		t.Fatal(err)
	}
}

func TestALineIsRemovedOrLoweredWithoutTheMenu(t *testing.T) {
	e := newEnv(t)
	id := e.three(t, 3)
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/menu/") {
			return false
		}
		w.WriteHeader(http.StatusInternalServerError)
		return true
	})
	out := e.update(t, noodles, Line{Line: id[0], Quantity: n(0)}, Line{Line: id[1], Quantity: n(1)},
		Line{Line: id[2], Quantity: n(9)}, Line{ItemID: tea})
	if got := results(out); !slices.Equal(got, []Result{Removed, Changed, Refused, Refused}) {
		t.Fatal(out.Outcomes)
	}
	if got := e.held(t, id); !slices.Equal(got, []string{"", "1x1312", "3x1311+1322"}) {
		t.Error(got)
	}
}

func TestASoldOutLineCanBeLoweredButNotRaised(t *testing.T) {
	for name, c := range map[string]struct {
		req  func(id string) Line
		want Result
		held []int
	}{
		"lowered by line": {func(id string) Line { return Line{Line: id, Quantity: n(1)} }, Changed, []int{1}},
		"lowered by item": {func(string) Line { return Line{ItemID: tea, Quantity: n(2)} }, Changed, []int{2}},
		"raised by line":  {func(id string) Line { return Line{Line: id, Quantity: n(4)} }, Refused, []int{3}},
		"raised by item":  {func(string) Line { return Line{ItemID: tea, Quantity: n(4)} }, Refused, []int{3}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.update(t, noodles, Line{ItemID: tea, Quantity: n(3)}).Outcomes[0].Line
			e.dev.SellOut(noodles, tea)
			if got := e.update(t, noodles, c.req(id)).Outcomes[0]; got.Result != c.want {
				t.Error(got.Result, got.Reason)
			}
			if got := quantities(e.lines(t, person, noodles)); !slices.Equal(got, c.held) {
				t.Error(got)
			}
		})
	}
}

func TestAnUncheckedSignInProvesNothingGone(t *testing.T) {
	for name, check := range map[string]func(http.ResponseWriter){
		"the check fails":       func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
		"the check is too fast": func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) },
		"a robot check": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"captcha"}`))
		},
	} {
		// The write ends the sign-in, which then reads as an empty basket, and the check of it fails.
		ended := func(e *env) {
			gone := false
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.Method == "DELETE":
					e.dev.AgeOut(devyandex.SessionA)
					gone = true
					w.WriteHeader(http.StatusUnauthorized)
				case gone && strings.Contains(r.URL.Path, "launch"):
					check(w)
				default:
					return false
				}
				return true
			})
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.three(t, 1)
			ended(e)
			out, err := Update(context.Background(), e.s, person, noodles, at, []Line{{Line: id[0], Quantity: n(0)}})
			if got := out.Outcomes[0]; err == nil || got.Result != Unclear || shown(got) != "null" || out.Bill != nil {
				t.Fatal(err, got.Result, shown(got), out.Bill)
			}
		})
		t.Run(name+", emptying", func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.three(t, 1)
			ended(e)
			got, err := Empty(context.Background(), e.s, person, at, []string{noodles}, false)
			if err == nil || len(got) != 1 || got[0].Emptied || got[0].Reason != emptyUnsure {
				t.Fatal(got, err)
			}
		})
	}
}

// pair seeds one line of soy and one of peanut with these quantities, and gives their ids.
func (e *env) pair(t *testing.T, soys, nuts int) []string {
	t.Helper()
	out := e.update(t, noodles, Line{ItemID: bowl, Quantity: n(soys), Options: pSoy}, Line{ItemID: bowl, Quantity: n(nuts), Options: pNut})
	return []string{out.Outcomes[0].Line, out.Outcomes[1].Line}
}

func TestChangingALineLeavesItsEqualAlone(t *testing.T) {
	e := newEnv(t)
	id := e.pair(t, 600, 400)
	before := len(e.writes(0))
	out := e.update(t, noodles, Line{Line: id[0], Options: pNut})
	if got := out.Outcomes[0]; got.Result != Changed || got.Line != id[0] || len(e.writes(before)) != 1 {
		t.Fatal(got.Result, got.Line, got.Reason, e.writes(before))
	}
	if got := e.held(t, id); !slices.Equal(got, []string{"600x1312", "400x1312"}) {
		t.Fatal(got)
	}
	// Run again, it finds the line already so.
	if got := e.update(t, noodles, Line{Line: id[0], Options: pNut}).Outcomes[0]; got.Result != Unchanged {
		t.Error("run again:", got.Result, got.Reason)
	}
	// By item and choices it could be either.
	before = len(e.writes(0))
	got := e.update(t, noodles, Line{ItemID: bowl, Options: pNut, Quantity: n(1)}).Outcomes[0]
	if got.Result != Refused || !strings.Contains(got.Reason, id[0]) || !strings.Contains(got.Reason, id[1]) || len(e.writes(before)) != 0 {
		t.Error(got.Result, got.Reason, e.writes(before))
	}
	// By its id each is still within reach.
	e.update(t, noodles, Line{Line: id[1], Quantity: n(2)})
	if got := e.held(t, id); !slices.Equal(got, []string{"600x1312", "2x1312"}) {
		t.Error(got)
	}
}

// A dish can be held plain and with a choice, which none of the made-up Yandex's dishes allows.
func TestAnItemOnSeveralLinesIsNotGuessedWithoutTheMenu(t *testing.T) {
	cart := yandex.Cart{Lines: []yandex.CartLine{{ID: "11", ItemID: "7", Quantity: 3}, {ID: "22", ItemID: "7", Quantity: 1, Picks: pSoy}}}
	u := &update{req: []Line{{ItemID: "7", Quantity: n(1)}}, lines: make([]lineState, 1)}
	u.plan(cart)
	l := u.lines[0]
	if l.open() != nil || l.out.Result != Refused || !strings.Contains(l.out.Reason, "11, 22") {
		t.Fatal(l.open(), l.out.Result, l.out.Reason)
	}
}

func TestARefusalAfterAnEmptyingIsSettledByTheBasket(t *testing.T) {
	for name, c := range map[string]struct {
		refused string // the request answered 400
		emptied bool
		reason  string
	}{
		"of the reading back": {"full-carts", true, ""},
		"of the emptying":     {"/api/v2/cart", false, "Yandex refused to empty it"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.update(t, noodles, Line{ItemID: tea})
			sent, done := false, false
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				sent = sent || r.Method == "DELETE"
				if done || !sent || !strings.HasSuffix(r.URL.Path, c.refused) {
					return false
				}
				done = true
				w.WriteHeader(http.StatusBadRequest)
				return true
			})
			got, err := Empty(context.Background(), e.s, person, at, []string{noodles}, false)
			if err != nil || len(got) != 1 || got[0].Emptied != c.emptied || got[0].Reason != c.reason {
				t.Fatal(got, err)
			}
		})
	}
}

func TestAChangeThatNeverLeftIsNotCalledSent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.update(t, noodles, Line{ItemID: tea})
	// A line id that is not in Yandex's form never reaches a request.
	e.editCart(true, func(cart map[string]any) { cart["items"].([]any)[0].(map[string]any)["id"] = "a/b" })
	out := e.update(t, noodles, Line{Line: "a/b", Quantity: n(0)})
	if out.Sent || out.Outcomes[0].Result != Refused {
		t.Error(out.Sent, out.Outcomes[0])
	}
}

func TestALineMovedToOtherChoicesLeavesRoomForANewOneWithTheOld(t *testing.T) {
	for name, c := range map[string]struct {
		req  func(id string) []Line
		want []string
		done []Result
	}{
		"the change named first": {func(id string) []Line {
			return []Line{{Line: id, Options: pNut}, {ItemID: bowl, Options: pSoy}}
		}, []string{"1x1312", "1x1311"}, []Result{Changed, Added}},
		"the addition named first": {func(id string) []Line {
			return []Line{{ItemID: bowl, Options: pSoy}, {Line: id, Options: pNut}}
		}, []string{"1x1312", "1x1311"}, []Result{Added, Changed}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := e.three(t, 1)
			out := e.update(t, noodles, c.req(id[0])...)
			if got := results(out); !slices.Equal(got, c.done) {
				t.Errorf("%v: %+v", got, out.Outcomes)
			}
			if got := e.held(t, id); !slices.Equal(got, c.want) {
				t.Errorf("basket %q, want %q", got, c.want)
			}
		})
	}
}

// An addition sent while the line still has these choices would be added to that line by Yandex.
func TestANewLineIsNotSentWhileTheOldOneStillHasItsChoices(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.three(t, 1)
	e.failWrite(1, http.StatusBadRequest, false)
	out := e.update(t, noodles, Line{ItemID: bowl, Options: pSoy}, Line{Line: id[0], Options: pNut})
	if got := results(out); !slices.Equal(got, []Result{Refused, Refused}) {
		t.Errorf("%v: %+v", got, out.Outcomes)
	}
	if got := e.held(t, id); !slices.Equal(got, []string{"1x1311"}) {
		t.Errorf("basket %q", got)
	}
}

func TestAskingForWhatTheBasketHoldsAlreadySaysHowToGetMore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.update(t, noodles, Line{ItemID: tea})
	for _, req := range []Line{{ItemID: tea}, {ItemID: tea, Quantity: n(1)}} {
		o := e.update(t, noodles, req).Outcomes[0]
		if o.Result != Unchanged || !strings.Contains(o.Reason, "new total") {
			t.Errorf("%+v", o)
		}
	}
}

func TestADishSentWithNoChoicesIsToldWhichOnesItNeeds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	o := e.update(t, noodles, Line{ItemID: bowl}).Outcomes[0]
	var required []string
	for _, g := range o.Groups {
		if g.Required {
			required = append(required, g.Name)
		}
	}
	if len(required) == 0 || !strings.Contains(o.Reason, required[0]) || strings.Contains(o.Reason, "empty list") {
		t.Error(required, o.Reason)
	}
}

func TestAWeighedLineSaysWhatAStepWeighs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.update(t, noodles, Line{ItemID: tea})
	e.editCart(true, func(cart map[string]any) {
		item := cart["items"].([]any)[0].(map[string]any)["place_menu_item"].(map[string]any)
		item["is_catch_weight"], item["weight_data"] = true, map[string]any{"price_per_kg": "900", "quantim_value_g": 500}
	})
	id := e.lines(t, person, noodles)[0].ID
	for _, req := range []Line{{Line: id, Quantity: n(1)}, {Line: id, Quantity: n(0)}} {
		if o := e.update(t, noodles, req).Outcomes[0]; o.StepGrams != 500 {
			t.Errorf("%+v", o)
		}
	}
}
