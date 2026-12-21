package wallapop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	hashRe     = regexp.MustCompile(`^[a-z0-9]{12}$`)
	nextDataRe = regexp.MustCompile(`<script id="__NEXT_DATA__" type="application/json">(.*?)</script>`)
)

// IsHash reports whether ref looks like a Wallapop 12-character hash.
func IsHash(ref string) bool { return hashRe.MatchString(ref) }

// ItemRef accepts a hash or an item URL. Bare numeric ids cannot be resolved
// (the item page needs the slug), so they are rejected with a hint.
func itemSlugFromRef(ref string) (slug string, ok bool) {
	ref = strings.TrimSpace(ref)
	if u, err := url.Parse(ref); err == nil && u.Host != "" && strings.Contains(u.Path, "/item/") {
		_, slug, _ = strings.Cut(u.Path, "/item/")
		return strings.Trim(slug, "/"), slug != ""
	}
	return "", false
}

// Item returns the full detail for a hash or URL. Hashes need two requests
// (the API detail has the slug; the page has the reserved/sold flags); URLs
// need one because the page carries everything.
func (c *Client) Item(ctx context.Context, ref string) (Item, error) {
	if slug, ok := itemSlugFromRef(ref); ok {
		page, err := c.itemFromPage(ctx, slug)
		if err != nil {
			return Item{}, err
		}
		detail, err := c.itemFromAPI(ctx, page.Hash)
		if err != nil {
			// The page knows the item but the API does not. Report the page
			// rather than nothing, the way the hash path reports the detail.
			var e *Error
			if asError(err, &e) && e.Kind == KindNotFound {
				return page, nil
			}
			return Item{}, err
		}
		return mergeItem(page, detail), nil
	}
	if !IsHash(ref) {
		return Item{}, badItemRef(ref)
	}
	detail, err := c.itemFromAPI(ctx, ref)
	if err != nil {
		return Item{}, err
	}
	page, err := c.itemFromPage(ctx, pathTail(detail.URL))
	if err != nil {
		// The API knows the item but the page does not: keep the detail and
		// flag it as expired, which is how Wallapop hides removed items.
		var e *Error
		if asError(err, &e) && e.Kind == KindNotFound {
			detail.Expired = true
			return detail, nil
		}
		return Item{}, err
	}
	return mergeItem(page, detail), nil
}

// mergeItem combines the two views of a listing, whichever order they were
// fetched in. The rendered page is a snapshot and can lag, so every field a
// write can change is taken from the detail endpoint, the API of record, even
// when it is empty or zero: `item edit` resends the fields it is not changing,
// and a stale value read back here would revert the listing. The page keeps
// what it alone knows, which is the flags, counters and slug it was built
// with.
func mergeItem(page, detail Item) Item {
	page.Title = detail.Title
	page.Description = detail.Description
	page.Condition = detail.Condition
	page.Price = detail.Price
	page.Images = detail.Images

	// Currency is not writable, so a stale one cannot revert anything, and
	// falling back beats blanking the output.
	page.Currency = firstNonEmpty(detail.Currency, page.Currency)
	// Category is the exception: the page carries the whole taxonomy path,
	// detail only its root, and editLeafID needs the path.
	page.Category = firstNonEmpty(page.Category, detail.Category)
	// Only the detail endpoint exposes the category attribute table, and
	// `item edit` has to resend it or the write clears it.
	page.Attributes = detail.Attributes
	// So does the seller's shipping toggle: the page only knows whether the
	// item could be shipped.
	page.Delivery = detail.Delivery
	page.Shippable = detail.Shippable
	return page
}

func badItemRef(ref string) *Error {
	return Usage("%q is not an item hash or item URL. Pass the 12-character hash or the full es.wallapop.com/item/... link", ref)
}

// MyItem finds one of the account's own unsold listings by hash or item URL
// without touching the public detail, which 404s while a listing is expired.
// URLs match on the slug or its trailing numeric id (Wallapop's URL alias).
// A listing not in that list is a usage error, like a foreign one elsewhere.
func (c *Client) MyItem(ctx context.Context, ref string) (Item, error) {
	slug, isURL := itemSlugFromRef(ref)
	if !isURL && !IsHash(ref) {
		return Item{}, badItemRef(ref)
	}
	next := ""
	more := false
	for page := 0; page < MaxItemWalkPages; page++ {
		mine, cursor, err := c.userItemsPage(ctx, "/api/v3/user/items", next, true, "")
		if err != nil {
			return Item{}, err
		}
		for _, it := range mine {
			if it.Hash == ref || (isURL && slugMatches(pathTail(it.URL), slug)) {
				return it, nil
			}
		}
		more = cursor != "" && cursor != next
		if !more {
			break
		}
		next = cursor
	}
	if more {
		return Item{}, Usage("%s was not found in the first %d pages of your listings", ref, MaxItemWalkPages)
	}
	return Item{}, Usage("%s is not one of your listings (see `wallapop me items`)", ref)
}

// MaxItemWalkPages bounds every walk over the 40-per-page items endpoints:
// MyItem's search through the account's listings and UserItemsAll's walk
// through a seller's listings.
const MaxItemWalkPages = 50

// slugMatches compares a canonical slug ("old-thing-123") with a reference
// that is either that slug or its trailing numeric id ("123").
func slugMatches(canonical, ref string) bool {
	if canonical == ref {
		return true
	}
	i := strings.LastIndex(canonical, "-")
	return i >= 0 && canonical[i+1:] == ref
}

// ResolveItemHash turns any accepted item reference into its hash.
func (c *Client) ResolveItemHash(ctx context.Context, ref string) (string, error) {
	if IsHash(ref) {
		return ref, nil
	}
	it, err := c.Item(ctx, ref)
	if err != nil {
		return "", err
	}
	return it.Hash, nil
}

type itemDetail struct {
	ID    string `json:"id"`
	Title struct {
		Original string `json:"original"`
	} `json:"title"`
	Description struct {
		Original string `json:"original"`
	} `json:"description"`
	Taxonomy []struct {
		Name string `json:"name"`
	} `json:"taxonomy"`
	User struct {
		ID string `json:"id"`
	} `json:"user"`
	Slug  string `json:"slug"`
	Price struct {
		Cash money `json:"cash"`
	} `json:"price"`
	Images   images `json:"images"`
	Location struct {
		Latitude   float64 `json:"latitude"`
		Longitude  float64 `json:"longitude"`
		City       string  `json:"city"`
		PostalCode string  `json:"postal_code"`
		Country    string  `json:"country_code"`
	} `json:"location"`
	TypeAttributes typeAttrs      `json:"type_attributes"`
	Shipping       detailShipping `json:"shipping"`
	Favorited      flag           `json:"favorited"`
	Counters       struct {
		Views     int `json:"views"`
		Favorites int `json:"favorites"`
	} `json:"counters"`
	ModifiedDate msTime `json:"modified_date"`
}

// detailShipping separates what Wallapop would ship (item_is_shippable) from
// what the seller allows. Only both together mean a buyer can ask for it.
type detailShipping struct {
	ItemIsShippable     bool   `json:"item_is_shippable"`
	UserAllowsShipping  *bool  `json:"user_allows_shipping"`
	CostConfigurationID string `json:"cost_configuration_id"`
}

func (s detailShipping) shippable() bool {
	return s.ItemIsShippable && (s.UserAllowsShipping == nil || *s.UserAllowsShipping)
}

// delivery is the block an edit has to send back to keep shipping on, or nil
// when the seller has it off and there is nothing to preserve.
func (s detailShipping) delivery(attrs typeAttrs) *Delivery {
	if s.UserAllowsShipping == nil || !*s.UserAllowsShipping {
		return nil
	}
	d := &Delivery{AllowedByUser: true, CostConfigurationID: s.CostConfigurationID}
	if kg, ok := attrs[weightAttr].(float64); ok {
		d.MaxWeightKg = &kg
	}
	return d
}

// weightAttr is the shipping weight tier. The detail endpoint reports it as a
// string ("5.0") while the write only accepts a number.
const weightAttr = "up_to_kg"

func parseWeightKg(s string) (float64, bool) {
	kg, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(kg) || math.IsInf(kg, 0) || kg <= 0 {
		return 0, false
	}
	return kg, true
}

// typeAttrs decodes the category attribute table. Each entry arrives as a
// {"value": ...} object (recorded live: condition, and on vertical listings
// brand/model/year); entries shaped otherwise are skipped, since the item
// write payload takes flat scalars.
type typeAttrs map[string]any

func (m *typeAttrs) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := typeAttrs{}
	for k, v := range raw {
		var d struct {
			Value any `json:"value"`
		}
		if err := json.Unmarshal(v, &d); err == nil && d.Value != nil {
			out[k] = d.Value
		}
	}
	if s, ok := out[weightAttr].(string); ok {
		if kg, ok := parseWeightKg(s); ok {
			out[weightAttr] = kg
		}
	}
	*m = out
	return nil
}

func (m typeAttrs) str(key string) string {
	s, _ := m[key].(string)
	return s
}

func (c *Client) itemFromAPI(ctx context.Context, hash string) (Item, error) {
	var d itemDetail
	if err := c.getJSON(ctx, "/api/v3/items/"+hash, nil, false, &d); err != nil {
		return Item{}, err
	}
	if d.ID == "" {
		return Item{}, &Error{Kind: KindAPIChanged, Endpoint: "GET /api/v3/items/{hash}", Msg: "item detail came back without an id"}
	}
	return Item{
		Hash:        d.ID,
		Title:       d.Title.Original,
		Description: d.Description.Original,
		Price:       d.Price.Cash.Amount,
		Currency:    d.Price.Cash.Currency,
		Category:    taxonomyPath(d.Taxonomy),
		SellerHash:  d.User.ID,
		Condition:   d.TypeAttributes.str("condition"),
		Attributes:  d.TypeAttributes,
		Delivery:    d.Shipping.delivery(d.TypeAttributes),
		Shippable:   d.Shipping.shippable(),
		Favorited:   d.Favorited.Flag,
		Location:    Location{Lat: d.Location.Latitude, Lng: d.Location.Longitude, City: d.Location.City, PostalCode: d.Location.PostalCode, Country: d.Location.Country},
		Views:       d.Counters.Views,
		Favorites:   d.Counters.Favorites,
		Images:      d.Images.bigURLs(),
		URL:         c.itemURL(d.Slug),
		ModifiedAt:  d.ModifiedDate.Time,
	}, nil
}

// itemPage is the subset of the item page's __NEXT_DATA__ the CLI reads.
type itemPage struct {
	Props struct {
		PageProps struct {
			Item struct {
				ID     string `json:"id"`
				UserID string `json:"userId"`
				Title  struct {
					Original string `json:"original"`
				} `json:"title"`
				Description struct {
					Original string `json:"original"`
				} `json:"description"`
				Slug  string `json:"slug"`
				Price struct {
					Cash money `json:"cash"`
				} `json:"price"`
				Flags struct {
					Reserved bool `json:"reserved"`
					Sold     bool `json:"sold"`
					Expired  bool `json:"expired"`
					OnHold   bool `json:"onHold"`
				} `json:"flags"`
				ModifiedDate msTime `json:"modifiedDate"`
				Views        int    `json:"views"`
				Favorites    int    `json:"favorites"`
				Images       images `json:"images"`
				Location     struct {
					Latitude   float64 `json:"latitude"`
					Longitude  float64 `json:"longitude"`
					City       string  `json:"city"`
					PostalCode string  `json:"postalCode"`
					Country    string  `json:"countryCode"`
				} `json:"location"`
				Shipping struct {
					IsItemShippable bool `json:"isItemShippable"`
				} `json:"shipping"`
				Condition struct {
					Value string `json:"value"`
				} `json:"condition"`
				Taxonomies []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"taxonomies"`
			} `json:"item"`
		} `json:"pageProps"`
	} `json:"props"`
}

func (c *Client) itemFromPage(ctx context.Context, slug string) (Item, error) {
	var page itemPage
	if err := c.nextData(ctx, "/item/"+slug, &page); err != nil {
		return Item{}, err
	}
	it := page.Props.PageProps.Item
	if it.ID == "" {
		return Item{}, &Error{Kind: KindAPIChanged, Endpoint: "GET /item/{slug}", Msg: "item page has no item data"}
	}
	out := Item{
		Hash:        it.ID,
		Title:       it.Title.Original,
		Description: it.Description.Original,
		Price:       it.Price.Cash.Amount,
		Currency:    it.Price.Cash.Currency,
		SellerHash:  it.UserID,
		Condition:   it.Condition.Value,
		Reserved:    it.Flags.Reserved,
		Sold:        it.Flags.Sold,
		Expired:     it.Flags.Expired || it.Flags.OnHold,
		Shippable:   it.Shipping.IsItemShippable,
		Location:    Location{Lat: it.Location.Latitude, Lng: it.Location.Longitude, City: it.Location.City, PostalCode: it.Location.PostalCode, Country: it.Location.Country},
		Views:       it.Views,
		Favorites:   it.Favorites,
		Images:      it.Images.bigURLs(),
		URL:         c.itemURL(firstNonEmpty(it.Slug, slug)),
		ModifiedAt:  it.ModifiedDate.Time,
	}
	if n := len(it.Taxonomies); n > 0 {
		out.CategoryID, _ = strconv.Atoi(it.Taxonomies[0].ID)
		names := make([]string, 0, n)
		for _, t := range it.Taxonomies {
			names = append(names, t.Name)
		}
		out.Category = strings.Join(names, " > ")
	}
	return out, nil
}

// nextData fetches a web page and decodes its __NEXT_DATA__ blob. This is how
// the CLI reads state the JSON API does not expose (item flags, user hashes
// behind slugs).
func (c *Client) nextData(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.WebBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.currentUA())
	req.Header.Set("Accept", "text/html")
	endpoint := "GET " + path
	c.debugf("> GET %s", c.WebBase+path)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return c.netError(endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return c.netError(endpoint, err)
	}
	c.debugf("< %d %s (%d bytes)", resp.StatusCode, endpoint, len(raw))
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return &Error{Kind: KindNotFound, Status: resp.StatusCode, Endpoint: endpoint, Msg: "wallapop has no page at " + path}
	}
	if resp.StatusCode != http.StatusOK {
		// Pages get no browser user agent retry, so a 403 here may only be
		// CloudFront disliking the honest one. Pause renewals only when the
		// browser user agent already failed, or for a 429.
		if resp.StatusCode == http.StatusTooManyRequests || c.browserUAActive() {
			c.reportBlock(ctx, resp.StatusCode, raw)
		}
		return c.statusError(endpoint, resp.StatusCode, raw)
	}
	m := nextDataRe.FindSubmatch(raw)
	if m == nil {
		return &Error{Kind: KindAPIChanged, Status: resp.StatusCode, Endpoint: endpoint, Msg: "the wallapop page has no __NEXT_DATA__ block the cli can read"}
	}
	if err := json.Unmarshal(m[1], out); err != nil {
		return &Error{Kind: KindAPIChanged, Status: resp.StatusCode, Endpoint: endpoint, Body: "decode: " + err.Error(), Msg: "the wallapop page data has an unexpected shape"}
	}
	return nil
}

// SetFavorite adds or removes the item from the account's favorites.
func (c *Client) SetFavorite(ctx context.Context, hash string, on bool) error {
	_, err := c.do(ctx, request{method: http.MethodPut, base: c.APIBase, path: "/api/v3/items/" + hash + "/favorite", body: map[string]bool{"favorited": on}, auth: true}, nil)
	return err
}

// SetReserved toggles the reserved flag on one of the account's own items.
func (c *Client) SetReserved(ctx context.Context, hash string, on bool) error {
	_, err := c.do(ctx, request{method: http.MethodPut, base: c.APIBase, path: "/api/v3/items/" + hash + "/reserve", body: map[string]bool{"reserved": on}, auth: true}, nil)
	return ownWriteError(err)
}

// ownWriteError names what a bare 401/403 on an item write means. Wallapop
// answers writes on someone else's item that way, with no body (verified
// 2026-09-15: 401 for reserve and delete, 403 for sold), which the generic
// mapping would report as a dead session or a rate limit. Callers check
// ownership before writing; this covers the race when they lose it. A 401 or
// 403 that carries a body (Wallapop's auth envelope, CloudFront's HTML) keeps
// its generic classification.
func ownWriteError(err error) error {
	var e *Error
	if errors.As(err, &e) && e.Body == "" && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden) {
		e.Kind = KindGeneric
		e.Retryable = false
		e.Msg = "wallapop refused the write: the item is not listed by this account, or the session lapsed. Check `wallapop item show` and `wallapop auth status --check`"
	}
	return err
}

// ReactivateItem relists one of the account's own expired items. Mirrors the
// web catalog's "Reactivar" (PUT .../reactivate with an empty object). An
// expired item 404s on the public detail endpoint until this succeeds.
func (c *Client) ReactivateItem(ctx context.Context, hash string) error {
	_, err := c.do(ctx, request{method: http.MethodPut, base: c.APIBase, path: "/api/v3/items/" + hash + "/reactivate", body: map[string]any{}, auth: true}, nil)
	return ownWriteError(err)
}

// MarkSold marks one of the account's own items as sold. Irreversible on Wallapop.
func (c *Client) MarkSold(ctx context.Context, hash string) error {
	_, err := c.do(ctx, request{method: http.MethodPut, base: c.APIBase, path: "/api/v3/items/" + hash + "/sold", auth: true}, nil)
	return ownWriteError(err)
}

// DeleteItem removes one of the account's own items. Irreversible on Wallapop.
func (c *Client) DeleteItem(ctx context.Context, hash string) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, base: c.APIBase, path: "/api/v3/items/" + hash, auth: true}, nil)
	return ownWriteError(err)
}

type userItemsResponse struct {
	Data []struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Slug        string `json:"slug"`
		Images      images `json:"images"`
		Price       struct {
			Amount   float64 `json:"amount"`
			Currency string  `json:"currency"`
			Cash     *money  `json:"cash"`
		} `json:"price"`
		Shipping struct {
			ItemIsShippable bool `json:"item_is_shippable"`
		} `json:"shipping"`
		Reserved flag   `json:"reserved"`
		Sold     flag   `json:"sold"`
		Expired  flag   `json:"expired"`
		UserID   string `json:"user_id"`
	} `json:"data"`
	Meta struct {
		Next string `json:"next"`
	} `json:"meta"`
}

func (c *Client) userItems(ctx context.Context, path string, auth bool, sellerHash string) ([]Item, error) {
	items, _, err := c.userItemsPage(ctx, path, "", auth, sellerHash)
	return items, err
}

// userItemsPage reads one page; next is meta.next, passed back as ?since=
// for the following page (the web's cursor, 40 items per page).
func (c *Client) userItemsPage(ctx context.Context, path, since string, auth bool, sellerHash string) (items []Item, next string, err error) {
	var q url.Values
	if since != "" {
		q = url.Values{"since": {since}}
	}
	var raw userItemsResponse
	if err := c.getJSON(ctx, path, q, auth, &raw); err != nil {
		return nil, "", err
	}
	out := make([]Item, 0, len(raw.Data))
	for _, d := range raw.Data {
		price, cur := d.Price.Amount, d.Price.Currency
		if d.Price.Cash != nil {
			price, cur = d.Price.Cash.Amount, d.Price.Cash.Currency
		}
		out = append(out, Item{
			Hash:        d.ID,
			Title:       d.Title,
			Description: d.Description,
			Price:       price,
			Currency:    cur,
			SellerHash:  firstNonEmpty(d.UserID, sellerHash),
			Reserved:    d.Reserved.Flag,
			Sold:        d.Sold.Flag,
			Expired:     d.Expired.Flag,
			Shippable:   d.Shipping.ItemIsShippable,
			Images:      d.Images.bigURLs(),
			URL:         c.itemURL(d.Slug),
		})
	}
	return out, raw.Meta.Next, nil
}

// MyItems lists the account's active (or sold) listings.
func (c *Client) MyItems(ctx context.Context, sold bool) ([]Item, error) {
	path := "/api/v3/user/items"
	if sold {
		path += "/sold"
	}
	return c.userItems(ctx, path, true, "")
}

// MyFavorites lists the items the account has favorited.
func (c *Client) MyFavorites(ctx context.Context) ([]Item, error) {
	items, err := c.userItems(ctx, "/api/v3/user/items/favorited", true, "")
	for i := range items {
		items[i].Favorited = true
	}
	return items, err
}

func pathTail(u string) string {
	i := strings.LastIndex(u, "/")
	if i < 0 {
		return u
	}
	return u[i+1:]
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
