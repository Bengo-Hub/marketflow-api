package flp

import (
	"encoding/json"
	"strings"

	"github.com/bengobox/marketflow-api/internal/flp/seed"
)

// Product is a product of the official Forever catalogue (seed/products.json).
type Product struct {
	// ItemCode is the code the Forever shop sells it under; empty when the shop does not list it.
	ItemCode string `json:"item_code"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

// Key identifies the product in stored lists: its shop code, else its name.
func (p Product) Key() string {
	if p.ItemCode != "" {
		return p.ItemCode
	}
	return strings.ToLower(p.Name)
}

// OfficialProductCatalog is seed/products.json, the one list of Forever products. A second copy used
// to stand here, and on 2026-12-31 half of the codes in both opened another product in the shop
// (the code of Forever Kids opened Fields of Greens).
var OfficialProductCatalog = officialProducts()

func officialProducts() []Product {
	raw, err := seed.SeedFS.ReadFile("products.json")
	if err != nil {
		panic("flp: products.json: " + err.Error()) // embedded at build time
	}
	var file struct {
		Products []Product `json:"products"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		panic("flp: products.json: " + err.Error())
	}
	return file.Products
}
