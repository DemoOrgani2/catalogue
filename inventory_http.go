package catalogue

// inventory_http.go exposes stock to the orders service:
//
//   POST /stock/reservations                     {"reference": "...", "items": [{"id": "...", "quantity": 2}]}
//        201 the reservation; 409 {"error": "insufficient stock", "shortages": [...]} (nothing reserved)
//   POST /stock/reservations/{reference}/release  200 {"reference": "...", "released": true|false}
//   GET  /stock                                  stock levels (for administrators, through orders)
//   PUT  /stock/{id}           {"count": 50}     set a level
//   POST /stock/{id}/adjust    {"delta": -3}     change a level atomically (never below 0)
//
// All need the stock token (header X-Stock-Token, env STOCK_API_TOKEN), which only orders holds. Without a
// configured token they answer 503: stock can only change through orders. The front-end proxies only
// GET /catalogue*, so the browser cannot reach these either way.

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"

	"github.com/go-kit/kit/log"
	"github.com/gorilla/mux"
)

// StockTokenHeader carries the secret shared by orders and catalogue for stock changes.
const StockTokenHeader = "X-Stock-Token"

const maxReservationBody = 64 * 1024

type reserveRequest struct {
	Reference string      `json:"reference"`
	Items     []StockLine `json:"items"`
}

// MountInventory adds the stock endpoints to the router.
func MountInventory(r *mux.Router, inv *Inventory, token string, logger log.Logger) {
	mountLevels(r, inv, token, logger)
	r.Methods("POST").Path("/stock/reservations").Handler(requireToken(token, http.HandlerFunc(
		func(w http.ResponseWriter, req *http.Request) {
			var body reserveRequest
			dec := json.NewDecoder(io.LimitReader(req.Body, maxReservationBody))
			if err := dec.Decode(&body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "the request body could not be read"})
				return
			}
			res, err := inv.Reserve(body.Reference, body.Items)
			switch e := err.(type) {
			case nil:
				logger.Log("method", "Reserve", "reference", res.Reference, "lines", len(res.Items))
				writeJSON(w, http.StatusCreated, res)
			case ErrInsufficientStock:
				logger.Log("method", "Reserve", "reference", body.Reference, "result", "insufficient stock")
				writeJSON(w, http.StatusConflict, map[string]interface{}{"error": e.Error(), "shortages": e.Shortages})
			case ErrInvalidReservation:
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": e.Error()})
			default:
				if err == ErrReferenceUsed {
					writeJSON(w, http.StatusConflict, map[string]interface{}{"error": err.Error()})
					return
				}
				writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": err.Error()})
			}
		})))

	r.Methods("POST").Path("/stock/reservations/{reference}/release").Handler(requireToken(token, http.HandlerFunc(
		func(w http.ResponseWriter, req *http.Request) {
			ref := mux.Vars(req)["reference"]
			released, err := inv.Release(ref)
			switch err.(type) {
			case nil:
				logger.Log("method", "Release", "reference", ref, "released", released)
				writeJSON(w, http.StatusOK, map[string]interface{}{"reference": ref, "released": released})
			case ErrInvalidReservation:
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
			default:
				writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": err.Error()})
			}
		})))
}

type levelRequest struct {
	Count *int `json:"count"`
	Delta *int `json:"delta"`
}

func mountLevels(r *mux.Router, inv *Inventory, token string, logger log.Logger) {
	r.Methods("GET").Path("/stock").Handler(requireToken(token, http.HandlerFunc(
		func(w http.ResponseWriter, req *http.Request) {
			levels, err := inv.Levels()
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, levels)
		})))
	change := func(adjust bool) http.Handler {
		return requireToken(token, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			id := mux.Vars(req)["id"]
			var body levelRequest
			if err := json.NewDecoder(io.LimitReader(req.Body, 4096)).Decode(&body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "the request body could not be read"})
				return
			}
			var level StockLevel
			var err error
			if adjust {
				if body.Delta == nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "delta is required"})
					return
				}
				level, err = inv.AdjustLevel(id, *body.Delta)
			} else {
				if body.Count == nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "count is required"})
					return
				}
				level, err = inv.SetLevel(id, *body.Count)
			}
			switch err.(type) {
			case nil:
				logger.Log("method", "StockLevel", "id", id, "adjust", adjust, "count", level.Count)
				writeJSON(w, http.StatusOK, level)
			case ErrInvalidReservation:
				writeJSON(w, http.StatusConflict, map[string]interface{}{"error": err.Error(), "count": level.Count})
			default:
				if err == ErrNotFound {
					writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "no such sock"})
					return
				}
				writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": err.Error()})
			}
		}))
	}
	r.Methods("PUT").Path("/stock/{id}").Handler(change(false))
	r.Methods("POST").Path("/stock/{id}/adjust").Handler(change(true))
}

func requireToken(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if token == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"error": "stock changes are disabled: no stock API token is configured"})
			return
		}
		given := req.Header.Get(StockTokenHeader)
		if subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]interface{}{"error": "missing or wrong " + StockTokenHeader})
			return
		}
		next.ServeHTTP(w, req)
	})
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
