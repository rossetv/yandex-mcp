//go:build unported

package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rossetv/yandex-mcp/internal/images"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	maxStores        = 8  // stores a search answers with
	maxSearches      = 25 // searches in one search_items call
	defaultPerSearch = 8
	maxPerSearch     = 20
	maxImages        = 6       // items in one get_item_images call
	maxImageBytes    = 1 << 20 // all pictures of one answer together
	searchesAtOnce   = 3       // searches of one search_items call that run together
	// answerMargin is kept back from a call's time limit, to send what was collected.
	answerMargin = time.Second
)

// What an answer cut short by the time limit says: on each unfinished part, and once for the whole.
const (
	notInTime   = "Not finished: the time limit was reached. Ask for it again."
	partialSaid = " This answer is partial: the time limit was reached, and what has a problem saying so was not finished."
)

type findStoresIn struct {
	Query string `json:"query" jsonschema:"what to look for: a kind of store such as supermarket or pharmacy, or a store's name; may be empty to list stores near the address"`
}

type storeOut struct {
	Slug            string    `json:"store"` // what other tools take as store
	Link            string    `json:"app_link"`
	Open            *bool     `json:"open_now,omitempty"`
	ClosesAt        string    `json:"closes_at,omitempty"`
	EstimateMinutes int       `json:"delivery_minutes,omitempty"`
	DeliveryFee     *Money    `json:"delivery_fee,omitempty"`
	Rating          float64   `json:"rating,omitempty"`
	Untrusted       Untrusted `json:"untrusted"`
	Problem         string    `json:"problem,omitempty"` // why the details are missing
}

const (
	noDetails    = "The details of this store could not be read. Ask again later."
	noPicture    = "The picture could not be fetched; its link may still open it."
	noRoom       = "Not attached: this answer is full. Ask for this item on its own, or open the link."
	cutOffReason = "time limit"
)

type findStoresOut struct {
	DeliveredTo Untrusted  `json:"delivered_to"` // the name of the address the results are for
	Stores      []storeOut `json:"stores"`
}

type searchItemsIn struct {
	Store    string   `json:"store" jsonschema:"the store field from find_stores"`
	Searches []string `json:"searches" jsonschema:"up to 25 things to look for, one search each"`
	Limit    int      `json:"limit,omitempty" jsonschema:"most items per search, default 8, at most 20"`
}

type itemOut struct {
	ID            string    `json:"id"`
	Price         Money     `json:"price"`
	PreviousPrice *Money    `json:"previous_price,omitempty"`
	UnitPrice     string    `json:"unit_price,omitempty"`
	InStock       bool      `json:"in_stock"`
	MaxQuantity   int       `json:"max_quantity,omitempty"`
	ByWeight      bool      `json:"sold_by_weight"`
	ByPiece       bool      `json:"sold_by_piece,omitempty"` // priced by weight but bought by the piece
	GramsPerStep  int       `json:"grams_per_step,omitempty"`
	PricePerKg    *Money    `json:"price_per_kg,omitempty"`
	NeedsOptions  bool      `json:"needs_options"`
	Restricted    bool      `json:"age_restricted"`
	HasImage      bool      `json:"has_image"`
	Untrusted     Untrusted `json:"untrusted"`
}

type searchOut struct {
	Search  string    `json:"search"`
	Items   []itemOut `json:"items"`
	Problem string    `json:"problem,omitempty"` // why this search gave nothing; the others are unaffected
}

type searchItemsOut struct {
	Store   string      `json:"store"`
	Results []searchOut `json:"results"`
}

type itemImagesIn struct {
	Store   string   `json:"store" jsonschema:"the store field from find_stores"`
	ItemIDs []string `json:"item_ids" jsonschema:"up to 6 item ids from search_items"`
}

type pictureOut struct {
	ID        string    `json:"id"`
	Shown     bool      `json:"shown"`          // the picture is attached to this answer
	Link      string    `json:"link,omitempty"` // opens the picture, for when the app does not show it
	Untrusted Untrusted `json:"untrusted"`
	Problem   string    `json:"problem,omitempty"` // why the picture is not attached
}

type itemImagesOut struct {
	Pictures  []pictureOut `json:"pictures"`
	NotFound  []string     `json:"not_found,omitempty"` // well-formed ids the store does not have
	Malformed []string     `json:"malformed,omitempty"` // ids that are not item ids at all
}

func registerCatalog(r *registry) {
	readTool(r, "find_stores", "Find Yandex Eats stores that deliver to the person's chosen address, by kind or name. "+
		"The query may be empty. Gives each store's id (the store field other tools take), whether it is open, delivery time and fee, rating and a link that opens it in the Yandex Eats app.",
		findStores)
	readTool(r, "search_items", "Search one store for several items at once (a whole shopping list, up to 25 searches). "+
		"Takes the store field from find_stores. Gives each item's id, price, previous price, price per kg or litre, stock, most you can buy, whether it is sold by weight (in steps of grams_per_step; with sold_by_piece, that is the weight of one piece) and whether it needs options chosen.",
		searchItems)
	registerItemImages(r)
}

// address is where deliveries go: the chosen saved address, else the first saved one.
func address(ctx context.Context, c *Call) (wolt.Address, error) {
	ch, err := c.d.Accounts.Addresses(ctx, c.ID)
	if err != nil {
		return wolt.Address{}, err
	}
	for _, a := range ch.Addresses {
		if a.ID == ch.ChosenID {
			return a, nil
		}
	}
	if len(ch.Addresses) > 0 {
		return ch.Addresses[0], nil
	}
	return wolt.Address{}, refuse("No delivery address is saved on the Yandex account. Ask the person to add one in Yandex Eats and choose it %s.", chooseHow(c.d.Site, "address"))
}

func findStores(ctx context.Context, c *Call, in findStoresIn) (any, string, error) {
	ctx, cancel := collecting(ctx)
	defer cancel()
	addr, err := address(ctx, c)
	if err != nil {
		return nil, "", err
	}
	out := findStoresOut{DeliveredTo: Untrusted{Name: shortened(addr.Name)}}
	partial := false
	var failed error // the first store whose details could not be read
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		out.Stores, partial, failed = []storeOut{}, false, nil
		found, err := c.d.Wolt.SearchStores(ctx, tok, shortened(in.Query), addr.Lat, addr.Lon)
		if err != nil {
			return err
		}
		for _, s := range found {
			if !s.Delivers || len(out.Stores) == maxStores {
				continue
			}
			o := storeOut{Slug: s.Slug, Link: storeLink(c.d.Language, s), EstimateMinutes: s.EstimateMinutes,
				Rating: s.Rating, Untrusted: Untrusted{Name: shortened(s.Name)}}
			// A store whose details cannot be read is still listed, without them.
			if v, err := c.d.Wolt.VenueDynamic(ctx, tok, s.Slug, addr.Lat, addr.Lon); err == nil {
				o.Open = &v.Open
				o.ClosesAt = closingTime(v.ClosesAt)
				if v.EstimateMinutes > 0 {
					o.EstimateMinutes = v.EstimateMinutes
				}
				if fee, err := money(v.DeliveryFee); err == nil {
					o.DeliveryFee = &fee
				}
			} else if outOfTime(ctx) && !signInRefused(err) {
				o.Problem, partial, failed = notInTime, true, cmp.Or(failed, err)
			} else if mustSee(ctx, err) {
				return err
			} else {
				o.Problem, failed = noDetails, cmp.Or(failed, err)
			}
			out.Stores = append(out.Stores, o)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if failed != nil {
		c.d.Log.Warn("mcp store details failed", "cause", causeClass(failed))
	}
	if len(out.Stores) == 0 {
		return out, "No store that delivers to the address in delivered_to matched.", nil
	}
	said := fmt.Sprintf("%d stores deliver to the address in delivered_to; these results are for that address.", len(out.Stores))
	if partial {
		said += partialSaid
	}
	return out, said, nil
}

// mustSee reports an error that stops a call: a refused token (so the session refreshes) or a stopped context.
func mustSee(ctx context.Context, err error) bool {
	return signInRefused(err) || ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)
}

func signInRefused(err error) bool {
	return errors.Is(err, wolt.ErrUnauthorized) || errors.Is(err, wolt.ErrSignedOut)
}

// collecting is ctx ending a little early, so an answer cut short by time can still be sent.
func collecting(ctx context.Context) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, end.Add(-answerMargin))
	}
	return context.WithCancel(ctx)
}

func outOfTime(ctx context.Context) bool { return errors.Is(ctx.Err(), context.DeadlineExceeded) }

// closingTime is Yandex Eats' closing time in RFC 3339, or "" when it is not a time.
func closingTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ""
	}
	return t.Format(time.RFC3339)
}

const noStoreNamed = "No store with that name; use one from find_stores."

// noSuchStore turns Yandex Eats' 404 for a store into a sentence that says what to do.
func noSuchStore(err error) error {
	var st *wolt.StatusError
	if errors.As(err, &st) && st.Status == http.StatusNotFound {
		return refuse(noStoreNamed)
	}
	return err
}

// currency reads the store's currency for the delivery address.
func currency(ctx context.Context, c *Call, tok, slug string, addr wolt.Address) (string, error) {
	v, err := c.d.Wolt.VenueDynamic(ctx, tok, slug, addr.Lat, addr.Lon)
	if err != nil {
		return "", noSuchStore(err)
	}
	return v.Currency, nil
}

func searchItems(ctx context.Context, c *Call, in searchItemsIn) (any, string, error) {
	if err := wolt.CheckSlug(in.Store); err != nil {
		return nil, "", err
	}
	if len(in.Searches) == 0 || len(in.Searches) > maxSearches {
		return nil, "", refuse("Give between 1 and %d searches.", maxSearches)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultPerSearch
	}
	limit = min(limit, maxPerSearch)
	ctx, cancel := collecting(ctx)
	defer cancel()
	addr, err := address(ctx, c)
	if err != nil {
		return nil, "", err
	}
	out := searchItemsOut{Store: in.Store}
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		cur, err := currency(ctx, c, tok, in.Store, addr)
		if err != nil {
			return err
		}
		results := make([]searchOut, len(in.Searches))
		// Cancelled at the first error that stops the call, so no further search is started.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var (
			wg    sync.WaitGroup
			mu    sync.Mutex
			stop  error
			slots = make(chan struct{}, searchesAtOnce)
		)
		for i, q := range in.Searches {
			slots <- struct{}{}
			if ctx.Err() != nil {
				<-slots
				break
			}
			wg.Add(1)
			go func() {
				defer func() { <-slots; wg.Done() }()
				// A panic here would not reach the handler's recover, which covers the request goroutine only.
				defer func() {
					if r := recover(); r != nil {
						c.d.Log.Error("mcp panic", "tool", "search_items", "panic", fmt.Sprintf("%T", r))
						results[i] = searchOut{Search: shortened(q), Items: []itemOut{}, Problem: problemText(errors.New("the search failed"), c.d.Site)}
					}
				}()
				res, err := oneSearch(ctx, c, tok, in.Store, cur, q, limit)
				switch {
				case err == nil:
				case outOfTime(ctx) && !signInRefused(err):
					res.Problem = notInTime
				case mustSee(ctx, err):
					mu.Lock()
					stop = errors.Join(stop, err)
					mu.Unlock()
					cancel()
					return
				default:
					c.d.Log.Warn("mcp search failed", "cause", causeClass(err))
					res.Problem = problemText(err, c.d.Site)
				}
				results[i] = res
			}()
		}
		wg.Wait()
		if stop != nil {
			return stop
		}
		if outOfTime(ctx) {
			finished := false
			for i, r := range results {
				if r.Items == nil { // never started
					results[i] = searchOut{Search: shortened(in.Searches[i]), Items: []itemOut{}, Problem: notInTime}
				}
				finished = finished || results[i].Problem == ""
			}
			if !finished {
				return ctx.Err()
			}
		}
		out.Results = results
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	n, failed, unfinished := 0, 0, 0
	for _, r := range out.Results {
		n += len(r.Items)
		if r.Problem == notInTime {
			unfinished++
		} else if r.Problem != "" {
			failed++
		}
	}
	said := fmt.Sprintf("%d items found for %d searches.", n, len(out.Results))
	if failed > 0 {
		said += fmt.Sprintf(" %d searches failed; each says why under problem.", failed)
	}
	if unfinished > 0 {
		c.d.Log.Warn("mcp search cut off", "cause", cutOffReason)
		said += partialSaid
	}
	return out, said, nil
}

// oneSearch runs one search of search_items; on an error the result still names the search.
func oneSearch(ctx context.Context, c *Call, tok, store, cur, q string, limit int) (searchOut, error) {
	res := searchOut{Search: shortened(q), Items: []itemOut{}}
	found, err := c.d.Wolt.SearchItems(ctx, tok, store, cur, shortened(q))
	if err != nil {
		return res, err
	}
	for _, it := range found[:min(len(found), limit)] {
		o, err := itemView(c.d, it)
		if err != nil {
			return res, err
		}
		res.Items = append(res.Items, o)
	}
	return res, nil
}

func itemView(d *Deps, it wolt.Item) (itemOut, error) {
	price, err := money(it.Price)
	if err != nil {
		return itemOut{}, err
	}
	o := itemOut{ID: it.ID, Price: price, UnitPrice: it.UnitPrice, InStock: it.InStock, MaxQuantity: it.MaxQuantity,
		ByWeight: it.ByWeight, ByPiece: it.WeightInput == wolt.ByPiece, GramsPerStep: it.GramsPerStep, NeedsOptions: it.NeedsOptions, Restricted: it.Restricted,
		HasImage: it.ImageURL != "" && d.Pictures.Allowed(it.ImageURL) == nil, Untrusted: Untrusted{Name: shortened(it.Name)}}
	for _, p := range []struct {
		from *wolt.Money
		to   **Money
	}{{it.OriginalPrice, &o.PreviousPrice}, {it.PricePerKg, &o.PricePerKg}} {
		if p.from == nil {
			continue
		}
		m, err := money(*p.from)
		if err != nil {
			return itemOut{}, err
		}
		*p.to = &m
	}
	return o, nil
}

// registerItemImages adds get_item_images by hand: its answer carries pictures, which readTool's does not.
func registerItemImages(r *registry) {
	no := false
	d, g := r.d, r.gate
	r.names["get_item_images"] = true
	sdk.AddTool(r.s, &sdk.Tool{
		Name: "get_item_images",
		Description: "Show pictures of up to 6 items of one store, by item id. Each comes with a link to the picture, " +
			"for apps that do not show images in the answer.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: &no, OpenWorldHint: &no},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in itemImagesIn) (*sdk.CallToolResult, any, error) {
		id, ok := ctx.Value(callerKey{}).(string)
		if !ok {
			return answer(problemText(errors.New("no caller"), d.Site), nil, true), nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		var out itemImagesOut
		var shots []images.Image
		leave, err := g.enter(ctx, id)
		if err == nil {
			defer leave()
			out, shots, err = itemImages(ctx, &Call{ID: id, d: d}, in)
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				err = errTimeout
			}
			text := problemText(err, d.Site)
			res := answer(text, map[string]string{"error": text}, true)
			res.SetError(err) // for the log line; the content above stays
			return res, nil, nil
		}
		links := 0
		for _, p := range out.Pictures {
			if p.Link != "" {
				links++
			}
		}
		said := fmt.Sprintf("%d of %d pictures are attached; %d have a link.", len(shots), len(out.Pictures), links)
		if slices.ContainsFunc(out.Pictures, cutOff) {
			said += partialSaid
		}
		res := answer(said, out, false)
		for _, s := range shots {
			res.Content = append(res.Content, &sdk.ImageContent{Data: s.Data, MIMEType: s.MIMEType})
		}
		return res, out, nil
	})
}

func itemImages(ctx context.Context, c *Call, in itemImagesIn) (itemImagesOut, []images.Image, error) {
	if err := wolt.CheckSlug(in.Store); err != nil {
		return itemImagesOut{}, nil, err
	}
	if len(in.ItemIDs) == 0 || len(in.ItemIDs) > maxImages {
		return itemImagesOut{}, nil, refuse("Give between 1 and %d item ids.", maxImages)
	}
	out := itemImagesOut{Pictures: []pictureOut{}}
	var ids []string
	for _, id := range in.ItemIDs {
		if wolt.CheckID(id) != nil {
			out.Malformed = append(out.Malformed, shortened(id))
		} else {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil, nil
	}
	ctx, cancel := collecting(ctx)
	defer cancel()
	addr, err := address(ctx, c)
	if err != nil {
		return itemImagesOut{}, nil, err
	}
	var shots []images.Image
	fetched := false
	var refused error // the first picture address that is not allowed
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		out.Pictures, out.NotFound, shots, refused = []pictureOut{}, nil, nil, nil
		cur, err := currency(ctx, c, tok, in.Store, addr)
		if err != nil {
			return err
		}
		items, err := c.d.Wolt.ItemsByID(ctx, tok, in.Store, cur, ids)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		total := 0
		for _, it := range items {
			seen[it.ID] = true
			p := pictureOut{ID: it.ID, Untrusted: Untrusted{Name: shortened(it.Name)}}
			if err := c.d.Pictures.Allowed(it.ImageURL); err == nil {
				p.Link = it.ImageURL
				// One picture at a time, and none once the answer is full, so little is ever held in memory.
				if total >= maxImageBytes {
					p.Problem = noRoom
				} else {
					var img images.Image
					err := ctx.Err()
					if err == nil {
						img, err = c.d.Pictures.Fetch(ctx, it.ImageURL)
						fetched = true
					}
					switch {
					case err == nil:
						if total+len(img.Data) <= maxImageBytes {
							total += len(img.Data)
							shots = append(shots, img)
							p.Shown = true
						} else {
							p.Problem = noRoom
						}
					case outOfTime(ctx):
						p.Problem = notInTime
					case ctx.Err() != nil:
						return ctx.Err()
					default:
						p.Problem = noPicture
						c.d.Log.Warn("mcp picture failed", "cause", causeClass(err))
					}
				}
			} else if it.ImageURL != "" { // an item may simply have no picture
				refused = cmp.Or(refused, err)
			}
			out.Pictures = append(out.Pictures, p)
		}
		for _, id := range ids {
			if !seen[id] {
				out.NotFound = append(out.NotFound, id)
			}
		}
		return nil
	})
	if fetched {
		// Decoding leaves tens of megabytes resident in a small container: hand them back once, not per picture.
		debug.FreeOSMemory()
	}
	if refused != nil {
		c.d.Log.Warn("mcp picture address not allowed", "cause", causeClass(refused))
	}
	if slices.ContainsFunc(out.Pictures, cutOff) {
		c.d.Log.Warn("mcp pictures cut off", "cause", cutOffReason)
	}
	return out, shots, err
}

func cutOff(p pictureOut) bool { return p.Problem == notInTime }
