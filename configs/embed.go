// Package configs embeds the checked-in pricing table so a lone cc binary can
// still price counterfactual baselines.
package configs

import _ "embed"

// PricingJSON is the checked-in configs/pricing.json table.
//
//go:embed pricing.json
var PricingJSON []byte
