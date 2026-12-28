package catalogue

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/go-kit/kit/log"
	"github.com/gorilla/mux"
	"github.com/jmoiron/sqlx"
	"gopkg.in/DATA-DOG/go-sqlmock.v1"
)

func newInventory(t *testing.T) (*Inventory, sqlmock.Sqlmock, func()) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("stub database: %v", err)
	}
	inv := NewInventory(sqlx.NewDb(db, "sqlmock"), log.NewLogfmtLogger(os.Stderr))
	inv.schemaReady = true // schema creation is covered separately
	return inv, mock, func() { db.Close() }
}

func TestNormaliseMergesAndSortsLines(t *testing.T) {
	got, err := normalise([]StockLine{{"b", 1}, {"a", 2}, {"b", 3}})
	if err != nil {
		t.Fatal(err)
	}
	want := []StockLine{{"a", 2}, {"b", 4}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestNormaliseRejectsBadLines(t *testing.T) {
	for _, lines := range [][]StockLine{
		nil,
		{{"a", 0}},
		{{"a", -1}},
		{{"", 1}},
		{{"a", MaxLineQuantity}, {"a", 1}},
	} {
		if _, err := normalise(lines); err == nil {
			t.Errorf("%v: expected an error", lines)
		}
	}
}

func TestReserveTakesEveryLine(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation ").WithArgs("ref1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count - \\?").WithArgs(2, "a", 2).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO stock_reservation_item").WithArgs("ref1", "a", 2).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count - \\?").WithArgs(1, "b", 1).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO stock_reservation_item").WithArgs("ref1", "b", 1).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	res, err := inv.Reserve("ref1", []StockLine{{"b", 1}, {"a", 2}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Items, []StockLine{{"a", 2}, {"b", 1}}) {
		t.Errorf("items: %v", res.Items)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestReserveTakesNothingWhenAnyLineIsShort(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation ").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count").WithArgs(1, "a", 1).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO stock_reservation_item").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count").WithArgs(3, "holy", 3).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT name, count FROM sock").WithArgs("holy").
		WillReturnRows(sqlmock.NewRows([]string{"name", "count"}).AddRow("Holy", 1))
	mock.ExpectExec("UPDATE sock SET count").WithArgs(1, "zzz", 1).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT name, count FROM sock").WithArgs("zzz").
		WillReturnRows(sqlmock.NewRows([]string{"name", "count"}).AddRow("Classic", 0))
	mock.ExpectRollback()

	_, err := inv.Reserve("ref2", []StockLine{{"holy", 3}, {"a", 1}, {"zzz", 1}})
	short, ok := err.(ErrInsufficientStock)
	if !ok {
		t.Fatalf("expected ErrInsufficientStock, got %v", err)
	}
	want := []Shortage{{"holy", "Holy", 3, 1}, {"zzz", "Classic", 1, 0}}
	if !reflect.DeepEqual(short.Shortages, want) {
		t.Errorf("got %v, want %v", short.Shortages, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestReserveWithHeldReferenceReturnsExistingReservation(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation ").WillReturnError(errors.New("Duplicate entry"))
	mock.ExpectRollback()
	mock.ExpectQuery("SELECT released_at IS NOT NULL").WithArgs("ref3").
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(false))
	mock.ExpectQuery("SELECT sock_id AS id, quantity").WithArgs("ref3").
		WillReturnRows(sqlmock.NewRows([]string{"id", "quantity"}).AddRow("a", 2))

	res, err := inv.Reserve("ref3", []StockLine{{"a", 2}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Items, []StockLine{{"a", 2}}) || res.Released {
		t.Errorf("got %+v", res)
	}
}

func TestReserveWithReleasedReferenceIsRefused(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation ").WillReturnError(errors.New("Duplicate entry"))
	mock.ExpectRollback()
	mock.ExpectQuery("SELECT released_at IS NOT NULL").
		WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(true))
	mock.ExpectQuery("SELECT sock_id AS id, quantity").
		WillReturnRows(sqlmock.NewRows([]string{"id", "quantity"}).AddRow("a", 2))

	if _, err := inv.Reserve("ref4", []StockLine{{"a", 2}}); err != ErrReferenceUsed {
		t.Fatalf("expected ErrReferenceUsed, got %v", err)
	}
}

func TestReleasePutsStockBackOnce(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE stock_reservation SET released_at").WithArgs("ref5").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock JOIN stock_reservation_item").WithArgs("ref5").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	// Second release: already released, so no stock change.
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE stock_reservation SET released_at").WithArgs("ref5").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	if released, err := inv.Release("ref5"); err != nil || !released {
		t.Fatalf("first release: %v %v", released, err)
	}
	if released, err := inv.Release("ref5"); err != nil || released {
		t.Fatalf("second release: %v %v", released, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestReserveRejectsBadReference(t *testing.T) {
	inv, _, done := newInventory(t)
	defer done()
	for _, ref := range []string{"", "a b", strings.Repeat("x", 65), "../x"} {
		if _, err := inv.Reserve(ref, []StockLine{{"a", 1}}); err == nil {
			t.Errorf("%q: expected an error", ref)
		}
	}
}

func TestEnsureSchemaCreatesTablesOnce(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	inv := NewInventory(sqlx.NewDb(db, "sqlmock"), log.NewNopLogger())
	mock.ExpectExec("CREATE TABLE IF NOT EXISTS stock_reservation ").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("CREATE TABLE IF NOT EXISTS stock_reservation_item").WillReturnResult(sqlmock.NewResult(0, 0))
	if err := inv.EnsureSchema(); err != nil {
		t.Fatal(err)
	}
	if err := inv.EnsureSchema(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestStockEndpointsNeedTheToken(t *testing.T) {
	inv, _, done := newInventory(t)
	defer done()
	for _, tc := range []struct {
		configured, sent string
		want             int
	}{
		{"", "", http.StatusServiceUnavailable},
		{"", "anything", http.StatusServiceUnavailable},
		{"secret", "", http.StatusForbidden},
		{"secret", "wrong", http.StatusForbidden},
	} {
		r := mux.NewRouter()
		MountInventory(r, inv, tc.configured, log.NewNopLogger())
		for _, path := range []string{"/stock/reservations", "/stock/reservations/ref/release"} {
			req := httptest.NewRequest("POST", path, bytes.NewBufferString(`{"reference":"r","items":[{"id":"a","quantity":1}]}`))
			if tc.sent != "" {
				req.Header.Set(StockTokenHeader, tc.sent)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("%s configured=%q sent=%q: got %d, want %d", path, tc.configured, tc.sent, w.Code, tc.want)
			}
		}
	}
}

func TestReserveEndpointReportsShortagesAs409(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation ").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT name, count FROM sock").
		WillReturnRows(sqlmock.NewRows([]string{"name", "count"}).AddRow("Holy", 0))
	mock.ExpectRollback()

	r := mux.NewRouter()
	MountInventory(r, inv, "secret", log.NewNopLogger())
	req := httptest.NewRequest("POST", "/stock/reservations", bytes.NewBufferString(`{"reference":"r1","items":[{"id":"holy","quantity":1}]}`))
	req.Header.Set(StockTokenHeader, "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"available":0`) || !strings.Contains(w.Body.String(), `"name":"Holy"`) {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestAdjustLevelRefusesToGoBelowZero(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectExec("UPDATE sock SET count = COALESCE\\(count, 0\\) \\+ \\?").WithArgs(-5, "a", -5, MaxStock).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT sock_id AS id").WithArgs("a").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "count"}).AddRow("a", "A", 3))
	level, err := inv.AdjustLevel("a", -5)
	if _, ok := err.(ErrInvalidReservation); !ok {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if level.Count != 3 {
		t.Errorf("should report the unchanged level, got %d", level.Count)
	}
}

func TestAdjustLevelAddsAtomically(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	mock.ExpectExec("UPDATE sock SET count").WithArgs(10, "a", 10, MaxStock).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT sock_id AS id").WithArgs("a").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "count"}).AddRow("a", "A", 13))
	level, err := inv.AdjustLevel("a", 10)
	if err != nil || level.Count != 13 {
		t.Fatalf("got %+v %v", level, err)
	}
}

func TestSetLevelValidatesAndReportsUnknownSock(t *testing.T) {
	inv, mock, done := newInventory(t)
	defer done()
	if _, err := inv.SetLevel("a", -1); err == nil {
		t.Error("negative count accepted")
	}
	mock.ExpectExec("UPDATE sock SET count = \\?").WithArgs(7, "zz").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT sock_id AS id").WithArgs("zz").WillReturnRows(sqlmock.NewRows([]string{"id", "name", "count"}))
	if _, err := inv.SetLevel("zz", 7); err != ErrNotFound {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestLevelEndpointsNeedTheToken(t *testing.T) {
	inv, _, done := newInventory(t)
	defer done()
	r := mux.NewRouter()
	MountInventory(r, inv, "secret", log.NewNopLogger())
	for _, tc := range []struct{ method, path string }{{"GET", "/stock"}, {"PUT", "/stock/a"}, {"POST", "/stock/a/adjust"}} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(`{"count":1,"delta":1}`))
		req.Header.Set(StockTokenHeader, "wrong")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: got %d", tc.method, tc.path, w.Code)
		}
	}
}
