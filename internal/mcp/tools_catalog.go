package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rossetv/yandex-mcp/internal/images"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	maxSearches      = 25 // searches in one search_items call
	defaultPerSearch = 8
	maxPerSearch     = 20
	perStore         = 5       // items search_all_stores lists for one store
	maxImages        = 6       // items in one get_item_images call
	maxImageBytes    = 1 << 20 // all pictures of one answer together
	maxMenuDishes    = 150     // dishes of a restaurant's menu in one answer
	searchesAtOnce   = 3       // searches of one search_items call that run together
	// answerMargin is kept back from a call's time limit, to send what was collected.
	answerMargin = time.Second
)

// What an answer cut short by the time limit says: on each unfinished part, and once for the whole.
const (
	notInTime   = "Not finished: the time limit was reached. Ask for it again."
	partialSaid = " This answer is partial: the time limit was reached, and what has a problem saying so was not finished."
)

// What a search left out of a list carries, once Yandex Eats has asked for a robot check or for fewer calls.
const notMade = "Not made: Yandex Eats is asking for a robot check or for fewer calls. Try again later."

const (
	noPicture    = "The picture could not be fetched; its link may still open it."
	noRoom       = "Not attached: this answer is full. Ask for this item on its own, or open the link."
	cutOffReason = "time limit"
)

type searchItemsIn struct {
	Store    string   `json:"store" jsonschema:"the store field from find_stores"`
	Searches []string `json:"searches,omitempty" jsonschema:"up to 25 things to look for, one search each; leave out for a restaurant's menu"`
	Category string   `json:"category,omitempty" jsonschema:"with no searches: only this category of the menu"`
	Limit    int      `json:"limit,omitempty" jsonschema:"most items per search, default 8, at most 20"`
}

// itemText is what Yandex Eats or the store writes of an item.
type itemText struct {
	Name string `json:"name"`
	Size string `json:"size,omitempty"`
	// Choices are the dish's choices that hold the words, when the dish itself does not.
	Choices []string `json:"matching_choices,omitempty"`
}

type itemOut struct {
	ID            string `json:"item_id"`
	Price         Money  `json:"price"`
	PreviousPrice *Money `json:"previous_price,omitempty"`
	InStock       bool   `json:"in_stock"`
	Stock         *int   `json:"stock,omitempty"`
	ByWeight      *bool  `json:"sold_by_weight,omitempty"`
	GramsPerStep  int    `json:"grams_per_step,omitempty"`
	PricePerKg    *Money `json:"price_per_kg,omitempty"`
	Restricted    bool   `json:"age_restricted,omitempty"`
	ChoiceOnly    bool   `json:"matched_a_choice_only,omitempty"`
	// ByWeight, HasChoices and MustChoose are left out where a search does not say.
	HasChoices *bool    `json:"has_choices,omitempty"`
	MustChoose bool     `json:"choice_required,omitempty"`
	HasImage   bool     `json:"has_image"`
	Untrusted  itemText `json:"untrusted"`
}

type searchOut struct {
	Search  string    `json:"search"`
	Items   []itemOut `json:"items"`
	Matches int       `json:"matches"` // how many Yandex Eats found; items may hold fewer
	Cut     bool      `json:"cut,omitempty"`
	Problem string    `json:"problem,omitempty"` // why this search gave nothing; the others are unaffected
}

type searchItemsOut struct {
	Store   string      `json:"store"`
	Kind    yandex.Kind `json:"kind,omitempty"`
	Results []searchOut `json:"results"`
	Menu    []menuView  `json:"menu,omitempty"` // a restaurant's, when nothing was searched for
}

type menuDish struct {
	ID        string    `json:"item_id"`
	Price     Money     `json:"price"`
	InStock   bool      `json:"in_stock"`
	Untrusted Untrusted `json:"untrusted"`
}

type menuView struct {
	Dishes    []menuDish `json:"dishes"`
	Untrusted Untrusted  `json:"untrusted"` // the category's name
}

// menuViews shows the menu, cut after maxMenuDishes dishes, and says how many it left out. Every category
// is named all the same, to be asked for.
func menuViews(sections []yandex.MenuSection) (out []menuView, cut int, _ error) {
	shown := 0
	for _, s := range sections {
		v := menuView{Dishes: []menuDish{}, Untrusted: Untrusted{Name: shortened(s.Name)}}
		for _, it := range s.Items {
			if shown == maxMenuDishes {
				cut++
				continue
			}
			price, err := money(it.Price)
			if err != nil {
				return nil, 0, err
			}
			shown++
			v.Dishes = append(v.Dishes, menuDish{ID: it.ID, Price: price, InStock: it.InStock == nil || *it.InStock > 0,
				Untrusted: Untrusted{Name: shortened(it.Name)}})
		}
		out = append(out, v)
	}
	return out, cut, nil
}

func restaurantMenu(ctx context.Context, c *Call, in searchItemsIn) (any, string, error) {
	_, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return nil, "", err
	}
	var sections []yandex.MenuSection
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		client := c.d.Accounts.Client()
		kind, err := client.StoreKind(ctx, tok, in.Store, at)
		if err != nil {
			return noSuchStore(err)
		}
		if kind != yandex.KindRestaurant {
			return refuse("Only a restaurant has a menu to read: say what to look for in searches.")
		}
		sections, err = client.Menu(ctx, tok, in.Store, at)
		return noSuchStore(err)
	})
	if err != nil {
		return nil, "", err
	}
	if in.Category != "" {
		sections = slices.DeleteFunc(sections, func(s yandex.MenuSection) bool { return !strings.EqualFold(shortened(s.Name), in.Category) })
		if len(sections) == 0 {
			return nil, "", refuse("The menu has no category of that name; leave category out to see them all.")
		}
	}
	views, cut, err := menuViews(sections)
	if err != nil {
		return nil, "", err
	}
	said := "The restaurant's menu for today, by category. Names are under untrusted."
	switch {
	case cut > 0 && in.Category == "":
		said += fmt.Sprintf(" It is cut: %d more dishes are not shown. Ask for one category with category.", cut)
	case cut > 0:
		said += fmt.Sprintf(" It is cut: %d more dishes of it are not shown. Find them with searches.", cut)
	}
	return searchItemsOut{Store: shortened(in.Store), Kind: yandex.KindRestaurant, Results: []searchOut{}, Menu: views}, said, nil
}

type searchAllIn struct {
	Query string `json:"query" jsonschema:"what to look for, such as milk or a dish's name"`
	Kind  string `json:"kind,omitempty" jsonschema:"shop or restaurant, to search only those; empty for both"`
}

type matchOut struct {
	storeOut
	Items []itemOut `json:"items"`
}

type searchAllOut struct {
	DeliveredTo Untrusted  `json:"delivered_to"`
	Stores      []matchOut `json:"stores"`
}

type itemImagesIn struct {
	Store   string   `json:"store" jsonschema:"the store field from find_stores"`
	ItemIDs []string `json:"item_ids" jsonschema:"up to 6 item ids from a search of this store"`
}

type pictureOut struct {
	ID        string    `json:"item_id"`
	Shown     bool      `json:"shown"`          // the picture is attached to this answer
	Link      string    `json:"link,omitempty"` // opens the picture, for when the app does not show it
	Untrusted Untrusted `json:"untrusted"`
	Problem   string    `json:"problem,omitempty"` // why the picture is not attached
}

type itemImagesOut struct {
	Pictures []pictureOut `json:"pictures"`
	NotFound []string     `json:"not_found,omitempty"`
}

func registerCatalog(r *registry) {
	readTool(r, "search_items", "Search one store for several things at once (a whole shopping list, up to 25 searches), a shop or a restaurant. "+
		"Takes the store field from find_stores. Gives each item's item_id, price, previous price, stock, size, whether it is for adults only (size is Yandex's figure: where the name says otherwise, go by the name), "+
		"whether it is sold by weight (a quantity then counts steps of grams_per_step) and whether it has choices (get them with item_options). "+
		"At a restaurant the words are matched against dish names, descriptions and the names of choices, and with no searches it gives the menu. "+
		"A search with more matches than the limit is cut to the best ones and says so. "+
		"Names are usually Russian or Kazakh whatever the language setting, so search in those words, and try again so before saying the store does not have something.",
		searchItems)
	readTool(r, "search_all_stores", "Ask once which nearby stores have something (\"who has milk?\"), with each store's matching items and prices. "+
		"It is Yandex Eats' own search across stores: the answer is what Yandex chose to return, not proof that no other store has it or has it cheaper. "+
		"Names are usually Russian or Kazakh, so search in those words, and try again so before saying a store does not have something. "+
		"It does not say what is sold by weight: the price of loose goods may be for a weight step, so look the item up with search_items before adding it. "+
		"Prices leave out delivery, the service fee and the store's minimum: a basket shows the charges, and the minimum where Yandex gives one. To compare whole costs, first say that this "+
		"fills a basket at each store, and ask. Before filling, look with view_baskets and note what each store's basket holds: add beside it, "+
		"never lower or replace what the person has; a store's total includes it, so say so or allow for it when comparing. Afterwards put back "+
		"with update_basket only the lines you added or changed, to what they were; never use clear_baskets for that, as it also removes what was there before.",
		searchAllStores)
	registerItemImages(r)
}

// mustSee reports an error that stops a call: a refused sign-in (so the session hears of it) or a stopped context.
func mustSee(ctx context.Context, err error) bool {
	return signInRefused(err) || ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)
}

func signInRefused(err error) bool {
	return errors.Is(err, yandex.ErrUnauthorized) || errors.Is(err, yandex.ErrSignedOut)
}

// collecting is ctx ending a little early, so an answer cut short by time can still be sent.
func collecting(ctx context.Context) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, end.Add(-answerMargin))
	}
	return context.WithCancel(ctx)
}

func outOfTime(ctx context.Context) bool { return errors.Is(ctx.Err(), context.DeadlineExceeded) }

const noStoreNamed = "No store with that name delivers there; use one from find_stores."

// noSuchStore turns Yandex Eats' 404 for a store into a sentence that says what to do.
func noSuchStore(err error) error {
	var st *yandex.StatusError
	if errors.As(err, &st) && st.Status == http.StatusNotFound {
		return refuse(noStoreNamed)
	}
	return err
}

// deliveryPoint is where deliveries go, as Yandex Eats is asked about it.
func deliveryPoint(ctx context.Context, c *Call) (yandex.Address, yandex.Point, error) {
	addr, err := address(ctx, c)
	return addr, yandex.Point{Lat: addr.Lat, Lon: addr.Lon}, err
}

func searchItems(ctx context.Context, c *Call, in searchItemsIn) (any, string, error) {
	if len(in.Searches) == 0 {
		return restaurantMenu(ctx, c, in)
	}
	if in.Category != "" {
		return nil, "", refuse("Give searches or a category of the menu, not both.")
	}
	if len(in.Searches) > maxSearches {
		return nil, "", refuse("Give between 1 and %d searches.", maxSearches)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultPerSearch
	}
	limit = min(limit, maxPerSearch)
	ctx, cancel := collecting(ctx)
	defer cancel()
	_, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return nil, "", err
	}
	out := searchItemsOut{Store: shortened(in.Store)}
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		results := make([]searchOut, len(in.Searches))
		kinds := make([]yandex.Kind, len(in.Searches))
		// Cancelled at the first error that stops the call, so no further search is started.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var (
			held  atomic.Bool // Yandex Eats asked for a robot check or for fewer calls
			wg    sync.WaitGroup
			mu    sync.Mutex
			stop  error
			slots = make(chan struct{}, searchesAtOnce)
		)
		halt := func(err error) {
			mu.Lock()
			stop = errors.Join(stop, err)
			mu.Unlock()
			cancel()
		}
		search := c.d.Accounts.Client().StoreSearch(ctx, tok, in.Store, at)
		for i, q := range in.Searches {
			slots <- struct{}{}
			if ctx.Err() != nil || held.Load() {
				<-slots
				break
			}
			wg.Add(1)
			go func() {
				defer func() { <-slots; wg.Done() }()
				res := searchOut{Search: shortened(q), Items: []itemOut{}}
				// A panic here would not reach the handler's recover, which covers the request goroutine only.
				defer func() {
					if r := recover(); r != nil {
						c.d.Log.Error("mcp panic", "tool", "search_items", "panic", fmt.Sprintf("%T", r))
						res.Problem = problemText(errors.New("the search failed"), c.d.Site)
						results[i] = res
					}
				}()
				var err error
				if strings.TrimSpace(q) == "" {
					err = refuse("This search is empty.")
				} else {
					var found []yandex.Item
					kinds[i], found, err = search(shortened(q))
					if err == nil {
						err = res.take(c.d, kinds[i], found, limit)
					}
					// Yandex gives no shop product by its id, so those listed are kept for later calls.
					if err == nil && kinds[i] == yandex.KindShop {
						c.d.Accounts.Client().RememberShown(in.Store, found[:len(res.Items)], true)
					}
				}
				switch {
				case err == nil:
				case outOfTime(ctx) && !signInRefused(err):
					res.Problem = notInTime
				case yandex.HeldBack(err):
					held.Store(true)
					res.Problem = notMade
				case mustSee(ctx, err):
					halt(err)
					return
				// Every search of an unknown store would fail alike.
				case storeUnknown(err):
					halt(noSuchStore(err))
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
		for i, r := range results {
			if r.Items == nil { // never started, after a robot check or a 429
				results[i] = searchOut{Search: shortened(in.Searches[i]), Items: []itemOut{}, Problem: notMade}
			}
		}
		out.Results, out.Kind = results, cmp.Or(kinds...)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	n, failed, unfinished, unmade, cut, inside, none := 0, 0, 0, 0, 0, 0, 0
	for _, r := range out.Results {
		n += len(r.Items)
		for _, it := range r.Items {
			if it.ChoiceOnly {
				inside++
			}
		}
		if out.Kind == yandex.KindRestaurant && r.Problem == "" && len(r.Items) == 0 {
			none++
		}
		if r.Cut {
			cut++
		}
		if r.Problem == notMade {
			unmade++
		} else if r.Problem == notInTime {
			unfinished++
		} else if r.Problem != "" {
			failed++
		}
	}
	said := fmt.Sprintf("%d items listed for %d searches.", n, len(out.Results))
	if cut > 0 {
		said += fmt.Sprintf(" %d searches had more matches than are listed: they are cut to the best; search with more exact words to see others.", cut)
	}
	if inside > 0 {
		said += fmt.Sprintf(" %d listed item(s) match only by a choice inside the dish (matching_choices), not the dish itself: say so.", inside)
	}
	if none > 0 {
		said += fmt.Sprintf(" %d search(es) found nothing: no name, description or choice at this restaurant holds those words. "+
			"Try the Russian or Kazakh word, or a shorter one. Do not tell the person that the store lacks it.", none)
	}
	if failed > 0 {
		said += fmt.Sprintf(" %d searches failed; each says why under problem.", failed)
	}
	if unmade > 0 {
		c.d.Log.Warn("mcp search held back", "cause", "robot check or too many calls")
		said += fmt.Sprintf(" %d searches were not made, as Yandex Eats is asking for a robot check or for fewer calls; each says so under problem. Try them again later.", unmade)
	}
	if unfinished > 0 {
		c.d.Log.Warn("mcp search cut off", "cause", cutOffReason)
		said += partialSaid
	}
	return out, said, nil
}

func storeUnknown(err error) bool {
	var st *yandex.StatusError
	return errors.Is(err, yandex.ErrInvalidID) || errors.As(err, &st) && st.Status == http.StatusNotFound
}

// take keeps the best of one search's matches.
func (res *searchOut) take(d *Deps, kind yandex.Kind, found []yandex.Item, limit int) error {
	res.Matches, res.Cut = len(found), len(found) > limit
	for _, it := range found[:min(len(found), limit)] {
		o, err := itemView(d, it)
		if err != nil {
			return err
		}
		byWeight, has := it.Weight != nil, len(it.Groups) > 0
		o.ByWeight, o.HasChoices = &byWeight, &has
		o.MustChoose = slices.ContainsFunc(it.Groups, func(g yandex.OptionGroup) bool { return g.Required })
		res.Items = append(res.Items, o)
	}
	return nil
}

func itemView(d *Deps, it yandex.Item) (itemOut, error) {
	price, err := money(it.Price)
	if err != nil {
		return itemOut{}, err
	}
	o := itemOut{ID: it.ID, Price: price, InStock: it.InStock == nil || *it.InStock > 0, Stock: it.InStock, Restricted: it.Adult,
		HasImage:  it.ImageURL != "" && d.Pictures.Allowed(it.ImageURL) == nil,
		Untrusted: itemText{Name: shortened(it.Name), Size: shortened(it.Size)}}
	o.ChoiceOnly = len(it.Choices) > 0
	for _, name := range it.Choices[:min(len(it.Choices), perStore)] {
		o.Untrusted.Choices = append(o.Untrusted.Choices, shortened(name))
	}
	if o.PreviousPrice, err = moneyOf(it.OldPrice); err != nil {
		return itemOut{}, err
	}
	if w := it.Weight; w != nil {
		o.GramsPerStep = w.StepGrams
		if o.PricePerKg, err = moneyOf(&w.PerKg); err != nil {
			return itemOut{}, err
		}
	}
	return o, nil
}

// moneyOf is money for an amount that may be absent.
func moneyOf(m *yandex.Money) (*Money, error) {
	if m == nil {
		return nil, nil
	}
	out, err := money(*m)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func searchAllStores(ctx context.Context, c *Call, in searchAllIn) (any, string, error) {
	kind := yandex.Kind(in.Kind)
	if kind != "" && kind != yandex.KindShop && kind != yandex.KindRestaurant {
		return nil, "", refuse("kind is shop, restaurant or empty.")
	}
	words := shortened(strings.TrimSpace(in.Query))
	if words == "" {
		return nil, "", refuse("Say what to look for.")
	}
	addr, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return nil, "", err
	}
	var found []yandex.StoreMatch
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		found, err = c.d.Accounts.Client().SearchAll(ctx, tok, words, at, kind)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	// A store that only matched by its name is find_stores' business.
	found = slices.DeleteFunc(found, func(m yandex.StoreMatch) bool { return len(m.Items) == 0 })
	out := searchAllOut{DeliveredTo: Untrusted{Name: shortened(addr.Title)}, Stores: []matchOut{}}
	for _, m := range found[:min(len(found), maxStores)] {
		s := m.Store
		match := matchOut{storeOut: storeOut{Slug: s.Slug, Kind: s.Kind, Link: storeLink(c.d.Host, s), Open: s.Open, OpensAt: storeTime(s.OpensAt), ClosesAt: storeTime(s.ClosesAt),
			Untrusted: storeText{Name: shortened(s.Name), DeliveryTime: shortened(s.DeliveryText), Rating: shortened(s.Rating)}}, Items: []itemOut{}}
		shown := m.Items[:min(len(m.Items), perStore)]
		// A dish is left for its menu, which knows its choices.
		if s.Kind == yandex.KindShop {
			c.d.Accounts.Client().RememberShown(s.Slug, shown, false)
		}
		for _, it := range shown {
			o, err := itemView(c.d, it)
			if err != nil {
				return nil, "", err
			}
			match.Items = append(match.Items, o)
		}
		out.Stores = append(out.Stores, match)
	}
	said := "This is what Yandex Eats' own search across stores chose to return, asked once: it is not proof that no other store has it or has it cheaper."
	if len(out.Stores) == 0 {
		return out, "It named no store with a matching item. " + said, nil
	}
	open := make([]*bool, len(out.Stores))
	for i, s := range out.Stores {
		open[i] = s.Open
	}
	said = fmt.Sprintf("%d stores with matching items, each with a few of them. %s ", len(out.Stores), openCounts(open)) + said
	if more := len(found) - len(out.Stores); more > 0 {
		said += fmt.Sprintf(" %d more stores are left out.", more)
	}
	said += " These are item prices alone: they leave out delivery, the service fee and the store's minimum."
	return out, said, nil
}

// registerItemImages adds get_item_images by hand: its answer carries pictures, which readTool's does not.
func registerItemImages(r *registry) {
	no := false
	d, g := r.d, r.gate
	r.names["get_item_images"] = true
	sdk.AddTool(r.s, &sdk.Tool{
		Name: "get_item_images",
		Description: "Show pictures of up to 6 items of one store, by item_id. Each comes with a link to the picture, " +
			"for apps that do not show images in the answer. A shop's product must have come up in a search within the last hour.",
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
		if len(out.NotFound) > 0 {
			said += " The ids in not_found were not found: search the store for them first."
		}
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
	if len(in.ItemIDs) == 0 || len(in.ItemIDs) > maxImages {
		return itemImagesOut{}, nil, refuse("Give between 1 and %d item ids.", maxImages)
	}
	ctx, cancel := collecting(ctx)
	defer cancel()
	_, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return itemImagesOut{}, nil, err
	}
	out := itemImagesOut{}
	var shots []images.Image
	fetched := false
	var refused error // the first picture address that is not allowed
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		out.Pictures, out.NotFound, shots, refused = []pictureOut{}, nil, nil, nil
		items, err := c.d.Accounts.Client().ItemsByID(ctx, tok, in.Store, in.ItemIDs, at)
		if err != nil {
			return noSuchStore(err)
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
		for _, id := range in.ItemIDs {
			if !seen[id] {
				out.NotFound = append(out.NotFound, shortened(id))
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
