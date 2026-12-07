package market

import (
	"context"
	"net/url"

	"formawatch/internal/domain"
	"formawatch/internal/httpx"
)

type CatalogItem struct {
	ID        string
	Slug      string
	Languages map[string]struct {
		Name string `json:"name"`
	} `json:"i18n"`
	Tags          []string `json:"tags"`
	MaxRank       *int     `json:"maxRank"`
	MaxCharges    *int     `json:"maxCharges"`
	Subtypes      []string `json:"subtypes"`
	Tradable      *bool    `json:"tradable"`
	BulkTradable  *bool    `json:"bulkTradable"`
	MaxAmberStars *int     `json:"maxAmberStars"`
	MaxCyanStars  *int     `json:"maxCyanStars"`
}

func (i CatalogItem) Name(locale string) string {
	if name := i.Languages[locale].Name; name != "" {
		return name
	}
	if name := i.Languages["en"].Name; name != "" {
		return name
	}
	return i.Slug
}

func (c *Client) Catalog(ctx context.Context, q domain.Query) ([]CatalogItem, error) {
	q.Language = "en"
	var en []CatalogItem
	if err := c.get(ctx, "/v2/items", q, &en); err != nil {
		return nil, err
	}
	q.Language = "zh-hans"
	var zh []CatalogItem
	if err := c.get(ctx, "/v2/items", q, &zh); err != nil {
		return nil, err
	}
	if len(en) == 0 || len(zh) == 0 {
		return nil, &httpx.Error{Kind: httpx.Protocol}
	}
	local := make(map[string]CatalogItem, len(zh))
	for _, i := range zh {
		local[i.ID] = i
	}
	seen := make(map[string]bool, len(en))
	for n := range en {
		i := &en[n]
		if i.ID == "" || i.Slug == "" || seen[i.Slug] || i.Languages["en"].Name == "" || (i.MaxRank != nil && (*i.MaxRank < 0 || *i.MaxRank > 255)) {
			return nil, &httpx.Error{Kind: httpx.Protocol}
		}
		seen[i.Slug] = true
		if translated := local[i.ID]; translated.Slug == i.Slug && translated.Languages["zh-hans"].Name != "" {
			i.Languages["zh-hans"] = translated.Languages["zh-hans"]
		}
	}
	return en, nil
}

func (c *Client) CatalogItem(ctx context.Context, q domain.Query) (CatalogItem, error) {
	var item CatalogItem
	err := c.get(ctx, "/v2/item/"+url.PathEscape(q.Slug), q, &item)
	if err == nil && (item.ID == "" || item.Slug != q.Slug) {
		err = &httpx.Error{Kind: httpx.Protocol}
	}
	return item, err
}
