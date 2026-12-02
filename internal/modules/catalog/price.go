package catalog

// Price calculates principal in whole IDR. Bounds match Notipay's transaction
// API (not its separate credit top-up limits); total+unique is checked later.
// Percentage decomposes quotient/remainder before multiplication so even an
// int64-max base cannot overflow. The payable result, not undiscounted base,
// must fit the provider limit.
func Price(base int64, kind string, value int64) (int64, error) {
	if base < 1 {
		return 0, invalid("price_invalid")
	}
	principal := base
	switch kind {
	case "":
		if value != 0 {
			return 0, invalid("promo_invalid")
		}
	case "percent":
		if value <= 0 || value >= 100 {
			return 0, invalid("promo_invalid")
		}
		principal = base/10000*(100-value)*100 + base%10000*(100-value)/10000*100
	case "nominal":
		if value <= 0 || value >= base {
			return 0, invalid("promo_invalid")
		}
		principal = base - value
	case "price":
		if value <= 0 || value > base {
			return 0, invalid("promo_invalid")
		}
		principal = value
	default:
		return 0, invalid("promo_invalid")
	}
	if principal < 1 || principal > 10000000 {
		return 0, invalid("price_invalid")
	}
	return principal, nil
}
