package yandex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func isTransient(e error) bool { var t *TransientError; return errors.As(e, &t) }
func isStatus(e error) bool    { var s *StatusError; return errors.As(e, &s) }

func TestEachKindOfFailureIsTold(t *testing.T) {
	t.Parallel()
	launch := request{Method: http.MethodPost, Path: pathLaunch, Token: layout.Token}
	for _, tc := range []struct {
		name string
		call request
		h    http.HandlerFunc
		is   func(error) bool
	}{
		{"401", layout, answer(401, `{}`), func(e error) bool { return errors.Is(e, ErrUnauthorized) }},
		{"403 on launch", launch, answer(403, `{}`), func(e error) bool {
			return errors.Is(e, ErrForbidden) && isTransient(e) && !errors.Is(e, ErrUnauthorized)
		}},
		{"403 elsewhere", layout, answer(403, `{}`), isStatus},
		{"404", layout, answer(404, `[]`), isStatus},
		{"408", layout, answer(408, ``), isTransient},
		{"409", layout, answer(409, ``), isTransient},
		{"429", layout, answer(429, ``), isTransient},
		{"502", layout, answer(502, `<html>`), isTransient},
		{"a page", layout, answer(200, `<html>busy</html>`), isTransient},
		{"nothing", layout, answer(200, ``), isTransient},
		{"cut JSON", layout, answer(200, `{"A":`), isTransient},
		{"another shape", layout, answer(200, `{"A":"seven"}`), func(e error) bool { var s *shapeError; return errors.As(e, &s) }},
		{"captcha page", layout, answer(200, `<html><form action="/checkcaptcha">`), func(e error) bool { return errors.Is(e, ErrCaptcha) }},
		{"captcha answer", layout, answer(200, `{"type":"captcha","captcha":{}}`), func(e error) bool { return errors.Is(e, ErrCaptcha) }},
		{"captcha in place of a 403", launch, answer(403, `<html>smartcaptcha`), func(e error) bool { return errors.Is(e, ErrCaptcha) }},
		{"captcha redirect", layout, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/showcaptcha?x=1", http.StatusFound)
		}, func(e error) bool { return errors.Is(e, ErrCaptcha) }},
		{"captcha header", layout, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Yandex-Captcha", "1")
			_, _ = io.WriteString(w, `{}`)
		}, func(e error) bool { return errors.Is(e, ErrCaptcha) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := testClient(t, tc.h).do(context.Background(), tc.call, &answerA{})
			if err == nil || !tc.is(err) {
				t.Fatalf("got %T %v", err, err)
			}
		})
	}
}

func TestSuccessesThatCarryNothingToRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	empty := layout
	empty.EmptyOK = true
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		call request
		out  any
		ok   bool
	}{
		{"204 where an answer is due", answer(204, ""), layout, &answerA{}, false},
		{"empty where an answer is due", answer(200, ""), layout, &answerA{}, false},
		{"204 where that is expected", answer(204, ""), empty, &answerA{}, true},
		{"204 with nothing to read into", answer(204, ""), layout, nil, true},
		{"empty where that is expected", answer(200, ""), empty, &answerA{}, true},
		{"empty with nothing to read into", answer(200, ""), layout, nil, true},
		{"a page with nothing to read into", answer(200, "<html>"), layout, nil, false},
		{"a dish named captcha", answer(200, `{"name":"captcha burger"}`), layout, &answerA{}, true},
	} {
		if err := testClient(t, tc.h).do(ctx, tc.call, tc.out); (err == nil) != tc.ok || err != nil && !isTransient(err) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestOnlyAConflictOnTheCartIsTriedAgainAndOnlyOnce(t *testing.T) {
	t.Parallel()
	full := request{Method: http.MethodPost, Path: pathFullCarts, Token: layout.Token}
	for _, tc := range []struct {
		name     string
		call     request
		statuses []int
		calls    int
		ok       bool
	}{
		{"a conflict that passes", full, []int{409, 200}, 2, true},
		{"a conflict that stays", full, []int{409, 409, 200}, 2, false},
		{"another failure", full, []int{500, 200}, 1, false},
		{"a conflict elsewhere", layout, []int{409, 200}, 1, false},
	} {
		n := 0
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.statuses[min(n, len(tc.statuses)-1)])
			n++
			_, _ = io.WriteString(w, `{}`)
		})
		if err := c.do(context.Background(), tc.call, nil); (err == nil) != tc.ok || n != tc.calls {
			t.Errorf("%s: calls=%d err=%v", tc.name, n, err)
		}
	}
}

func refusal(t *testing.T, body string) *StatusError {
	t.Helper()
	err := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "visit-cookie"})
		w.WriteHeader(400)
		_, _ = io.WriteString(w, body)
	}).do(context.Background(), layout, nil)
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("got %v", err)
	}
	return se
}

func TestARefusalKeepsYandexsWordsAndCodeButDoesNotPrintThem(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ body, words, code string }{
		{`{"code":5,"err":"Invalid format","errors":{"item_options":["Choose a sauce","Choose a drink"],"group_id":"One only"}}`,
			"Invalid format; One only; Choose a sauce; Choose a drink", "5"},
		{`{"code":"place_not_found","message":"No such place"}`, "No such place", "place_not_found"},
		{`[{"code":"400","title":"cart not exists"}]`, "cart not exists", "400"},
		{`{"err":"  See https://somewhere.example/a?lat=51.1283 now\n please ","code":"no spaces here"}`, "See  now  please", ""},
		{`{"err":"` + strings.Repeat("ж", maxWords+50) + `"}`, strings.Repeat("ж", maxWords) + "…", ""},
		{`{"err":"bad cookie made-up-value"}`, "", ""},
		{`{"err":"bad visit visit-cookie"}`, "", ""},
		{`{"code":"made-up-value"}`, "", ""},
		{`{"code":"x.visit-cookie"}`, "", ""},
		{`{"code":"www.somewhere.example"}`, "", ""},
	} {
		se := refusal(t, tc.body)
		if se.Words() != tc.words || se.Code != tc.code || !se.Explained {
			t.Errorf("%.60s: words=%q code=%q explained=%v", tc.body, se.Words(), se.Code, se.Explained)
		}
		if tc.words != "" && strings.Contains(se.Error(), tc.words) {
			t.Errorf("Error shows the words: %v", se)
		}
	}
	if se := refusal(t, `gateway says no`); se.Explained || se.Words() != "" {
		t.Errorf("a bare page: %+v", se)
	}
}

func TestNoErrorShowsAURLACookieOrABody(t *testing.T) {
	t.Parallel()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	slow := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	slow.http.Timeout = 50 * time.Millisecond
	call := layout
	call.Token = "Session_id=hidden-value"
	call.Query = url.Values{}
	menu := request{Method: http.MethodGet, Path: "/api/v2/menu/retrieve/a-place", Token: call.Token,
		Query: url.Values{"latitude": {"51.1283"}}}
	for name, c := range map[string]*Client{
		"unreachable": New(testHost, WithBaseURL(gone.URL)),
		"slow":        slow,
		"cut off":     testClient(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
		"refused":     testClient(t, answer(400, `{"payload":"hidden-body"}`)),
		"broken":      testClient(t, answer(500, `hidden-body`)),
		"a page":      testClient(t, answer(200, `hidden-body`)),
	} {
		err := c.do(context.Background(), menu, &answerA{})
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		s := fmt.Sprintf("%v %+v %#v", err, err, err)
		var cause interface{ Cause() string }
		if errors.As(err, &cause) {
			s += cause.Cause()
		}
		for _, bad := range []string{"hidden-value", "hidden-body", "51.1283", "http://", "a-place"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s: the error shows %q: %s", name, bad, s)
			}
		}
	}
}

func TestOnlyARequestThatNeverLeftSaysSo(t *testing.T) {
	t.Parallel()
	short := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(as("a"), 50*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}

	paced := testClient(t, answer(200, `{}`), WithPace(0.001, 1))
	if err := paced.do(as("a"), layout, nil); err != nil {
		t.Fatal(err)
	}
	if err := paced.do(short(t), layout, nil); !errors.Is(err, ErrNotSent) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cut short while waiting its turn: %v", err)
	}
	var refused *RefusedError
	if err := paced.do(as("a"), request{Method: http.MethodPost, Path: "/api/v1/orders", Token: layout.Token}, nil); !errors.Is(err, ErrNotSent) || !errors.As(err, &refused) {
		t.Errorf("not on the list: %v", err)
	}

	slow := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	if err := slow.do(short(t), layout, nil); errors.Is(err, ErrNotSent) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cut short while waiting for the answer: %v", err)
	}

	// The first of the two went out, so the whole call may have.
	again := testClient(t, answer(409, ``), WithPace(0.001, 1))
	if err := again.do(short(t), request{Method: http.MethodPost, Path: pathFullCarts, Token: layout.Token}, nil); errors.Is(err, ErrNotSent) || !isTransient(err) {
		t.Errorf("cut short before the second send: %v", err)
	}
}

func TestAFailureAfterAChangeWentOutNeverSaysNothingWasSent(t *testing.T) {
	t.Parallel()
	const slug, line, nr = "made_up_shop", "1", madeUpOrderNr
	at := Point{Lat: 51.1283, Lon: 71.4305}
	for name, change := range map[string]func(context.Context, *Client) error{
		"add a line": func(ctx context.Context, c *Client) error {
			_, _, err := c.AddLine(ctx, layout.Token, at, slug, KindShop, "made-up-item", 1, nil)
			return err
		},
		"change a line": func(ctx context.Context, c *Client) error {
			_, err := c.ChangeLine(ctx, layout.Token, at, slug, line, 2, nil)
			return err
		},
		"remove a line": func(ctx context.Context, c *Client) error {
			return c.RemoveLine(ctx, layout.Token, at, slug, line)
		},
		"empty a basket": func(ctx context.Context, c *Client) error {
			return c.EmptyCart(ctx, layout.Token, at, slug)
		},
		"order": func(ctx context.Context, c *Client) error {
			_, err := c.PlaceOrder(ctx, layout.Token, slug, madeUpAddress, madeUpOffer())
			return err
		},
		"give up an order": func(ctx context.Context, c *Client) error {
			return c.CancelUnpaid(WithGiveUp(ctx, nr), layout.Token, nr)
		},
	} {
		var got atomic.Int32
		// One request is all the pace allows, so a second one waits until the context ends.
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			got.Add(1)
			if r.URL.Path != pathCarts {
				w.WriteHeader(http.StatusInternalServerError)
			}
		}, WithPace(0.001, 1), WithOrdering())
		ctx, cancel := context.WithTimeout(as("a"), 50*time.Millisecond)
		err := change(ctx, c)
		cancel()
		if err == nil || errors.Is(err, ErrNotSent) || got.Load() != 1 {
			t.Errorf("%s: received %d, says not sent %v: %v", name, got.Load(), errors.Is(err, ErrNotSent), err)
		}
		if name == "empty a basket" && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: what ended it is lost: %v", name, err)
		}
	}
}

func TestAShortCookieYandexSetsDoesNotHideItsReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ body, words, code string }{
		{`{"code":4030,"err":"Minimum order is 500"}`, "Minimum order is 500", "4030"},
		{`{"code":4030,"err":"bad visit long-visit-value"}`, "", "4030"},
		{`{"code":"x.long-visit-value","err":"No"}`, "No", ""},
	} {
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "is_gdpr", Value: "0"})
			// Kept, so it goes out with the second call as well.
			http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "0"})
			http.SetCookie(w, &http.Cookie{Name: "seen", Value: "long-visit-value"})
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, tc.body)
		})
		for range 2 {
			var se *StatusError
			if err := c.do(as("a"), layout, nil); !errors.As(err, &se) || se.Words() != tc.words || se.Code != tc.code {
				t.Errorf("%s: %v, words=%q code=%q", tc.body, err, se.Words(), se.Code)
			}
		}
	}
}

func TestThePersonsOwnCookieIsCaughtHoweverShort(t *testing.T) {
	t.Parallel()
	r := layout
	r.Token = "Session_id=own12"
	var se *StatusError
	err := testClient(t, answer(400, `{"code":"x.own12","err":"bad own12"}`)).do(context.Background(), r, nil)
	if !errors.As(err, &se) || se.Words() != "" || se.Code != "" {
		t.Errorf("%v: words=%q code=%q", err, se.Words(), se.Code)
	}
}
