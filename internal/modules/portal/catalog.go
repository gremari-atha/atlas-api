package portal

import (
	"errors"
	"net/http"
	"strconv"

	"atlas-api/internal/modules/catalog"
	"atlas-api/internal/response"
	"github.com/go-chi/chi/v5"
)

func catalogFailure(w http.ResponseWriter, r *http.Request, err error) {
	var problem *catalog.Error
	if errors.As(err, &problem) {
		fail(w, r, problem.Status, problem.Code)
		return
	}
	fail(w, r, 503, "catalog_unavailable")
}
func (h *Handler) publicCatalog(w http.ResponseWriter, r *http.Request) {
	page, limit, _ := response.ParsePagination(r)
	limit = min(limit, 100)
	items, total, err := catalog.NewStore(h.db).Catalog(r.Context(), identity(r).Tenant, page, limit)
	if err != nil {
		catalogFailure(w, r, err)
		return
	}
	response.JSON(w, 200, response.NewPaginationResponse(items, total, page, limit))
}
func (h *Handler) publicListing(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		fail(w, r, 404, "listing_not_found")
		return
	}
	item, err := catalog.NewStore(h.db).Detail(r.Context(), identity(r).Tenant, id)
	if err != nil {
		catalogFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": item})
}
func (h *Handler) quote(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ListingID int64  `json:"listing_id,string"`
		PromoCode string `json:"promo_code"`
	}
	if !decode(w, r, &input) {
		return
	}
	value, err := catalog.NewStore(h.db).Quote(r.Context(), identity(r).Tenant, input.ListingID, input.PromoCode)
	if err != nil {
		catalogFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": value})
}
