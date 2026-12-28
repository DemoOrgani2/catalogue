package catalogue

// inventory.go keeps stock levels (the sock.count column) in step with orders.
//
// Stock is taken by a reservation, identified by a reference chosen by the caller (the orders service):
// every line of the reservation is taken in one transaction, or none is. Releasing a reservation puts back
// exactly what it took, once: releasing again, or releasing an unknown reference, changes nothing. That
// makes both calls safe to retry.

import (
	"database/sql"
	"errors"
	"regexp"
	"sort"
	"sync"

	"github.com/go-kit/kit/log"
	"github.com/jmoiron/sqlx"
)

// MaxReservationLines and MaxLineQuantity bound a single reservation.
const (
	MaxReservationLines = 100
	MaxLineQuantity     = 10000
)

var referencePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// StockLine is a quantity of one sock.
type StockLine struct {
	ID       string `json:"id" db:"id"`
	Quantity int    `json:"quantity" db:"quantity"`
}

// Shortage describes a line that could not be reserved.
type Shortage struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Requested int    `json:"requested"`
	Available int    `json:"available"`
}

// Reservation is the stock taken under one reference.
type Reservation struct {
	Reference string      `json:"reference"`
	Items     []StockLine `json:"items"`
	Released  bool        `json:"released"`
}

// ErrInvalidReservation is returned for a malformed reservation request.
type ErrInvalidReservation struct{ Reason string }

func (e ErrInvalidReservation) Error() string { return e.Reason }

// ErrInsufficientStock is returned when one or more lines cannot be reserved. Nothing was reserved.
type ErrInsufficientStock struct{ Shortages []Shortage }

func (e ErrInsufficientStock) Error() string { return "insufficient stock" }

// ErrReferenceUsed is returned when a reference was already used for a reservation that has been released.
var ErrReferenceUsed = errors.New("reservation reference already used")

// Inventory reserves and releases stock.
type Inventory struct {
	db     *sqlx.DB
	logger log.Logger

	schemaMu    sync.Mutex
	schemaReady bool
}

// NewInventory returns an Inventory backed by the catalogue database.
func NewInventory(db *sqlx.DB, logger log.Logger) *Inventory {
	return &Inventory{db: db, logger: logger}
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS stock_reservation (
		reference varchar(64) NOT NULL,
		created_at datetime NOT NULL,
		released_at datetime NULL,
		PRIMARY KEY(reference)
	) ENGINE=InnoDB`,
	`CREATE TABLE IF NOT EXISTS stock_reservation_item (
		reference varchar(64) NOT NULL,
		sock_id varchar(40) NOT NULL,
		quantity int NOT NULL,
		PRIMARY KEY(reference, sock_id)
	) ENGINE=InnoDB`,
}

// EnsureSchema creates the reservation tables if they do not exist. Databases created before this feature
// do not have them (the init script only runs on an empty volume). Called lazily, so the service still
// starts while the database is unavailable.
func (inv *Inventory) EnsureSchema() error {
	inv.schemaMu.Lock()
	defer inv.schemaMu.Unlock()
	if inv.schemaReady {
		return nil
	}
	for _, stmt := range schema {
		if _, err := inv.db.Exec(stmt); err != nil {
			return err
		}
	}
	inv.schemaReady = true
	return nil
}

// normalise validates the lines and merges repeated ids, sorted by id so concurrent reservations lock rows
// in the same order (no deadlocks).
func normalise(lines []StockLine) ([]StockLine, error) {
	if len(lines) == 0 {
		return nil, ErrInvalidReservation{"a reservation needs at least one item"}
	}
	if len(lines) > MaxReservationLines {
		return nil, ErrInvalidReservation{"too many items in one reservation"}
	}
	totals := map[string]int{}
	for _, l := range lines {
		if l.ID == "" || len(l.ID) > 40 {
			return nil, ErrInvalidReservation{"every item needs a valid id"}
		}
		if l.Quantity < 1 || l.Quantity > MaxLineQuantity {
			return nil, ErrInvalidReservation{"item quantities must be between 1 and 10000"}
		}
		totals[l.ID] += l.Quantity
		if totals[l.ID] > MaxLineQuantity {
			return nil, ErrInvalidReservation{"item quantities must be between 1 and 10000"}
		}
	}
	merged := make([]StockLine, 0, len(totals))
	for id, q := range totals {
		merged = append(merged, StockLine{ID: id, Quantity: q})
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].ID < merged[j].ID })
	return merged, nil
}

// ValidReference reports whether ref can be used as a reservation reference.
func ValidReference(ref string) bool {
	return referencePattern.MatchString(ref)
}

// Reserve takes stock for every line, or none. Reserving again with the reference of a reservation that is
// still held returns that reservation unchanged (so a retried request does not take stock twice).
func (inv *Inventory) Reserve(reference string, lines []StockLine) (Reservation, error) {
	if !ValidReference(reference) {
		return Reservation{}, ErrInvalidReservation{"reference must be 1-64 letters, digits, '-' or '_'"}
	}
	merged, err := normalise(lines)
	if err != nil {
		return Reservation{}, err
	}
	if err := inv.EnsureSchema(); err != nil {
		inv.logger.Log("database error", err)
		return Reservation{}, ErrDBConnection
	}

	tx, err := inv.db.Beginx()
	if err != nil {
		inv.logger.Log("database error", err)
		return Reservation{}, ErrDBConnection
	}
	defer tx.Rollback() // no-op after Commit

	// The primary key makes the reference single-use, even for concurrent requests.
	if _, err := tx.Exec("INSERT INTO stock_reservation (reference, created_at) VALUES (?, UTC_TIMESTAMP())", reference); err != nil {
		tx.Rollback()
		existing, findErr := inv.find(reference)
		if findErr == nil {
			if existing.Released {
				return Reservation{}, ErrReferenceUsed
			}
			return existing, nil
		}
		inv.logger.Log("database error", err)
		return Reservation{}, ErrDBConnection
	}

	var shortages []Shortage
	for _, l := range merged {
		// Guarded decrement: only succeeds while enough is left, so stock never goes below zero.
		res, err := tx.Exec("UPDATE sock SET count = count - ? WHERE sock_id = ? AND count >= ?", l.Quantity, l.ID, l.Quantity)
		if err != nil {
			inv.logger.Log("database error", err)
			return Reservation{}, ErrDBConnection
		}
		n, err := res.RowsAffected()
		if err != nil {
			inv.logger.Log("database error", err)
			return Reservation{}, ErrDBConnection
		}
		if n == 1 {
			if _, err := tx.Exec("INSERT INTO stock_reservation_item (reference, sock_id, quantity) VALUES (?, ?, ?)", reference, l.ID, l.Quantity); err != nil {
				inv.logger.Log("database error", err)
				return Reservation{}, ErrDBConnection
			}
			continue
		}
		shortage := Shortage{ID: l.ID, Requested: l.Quantity}
		var row struct {
			Name  sql.NullString `db:"name"`
			Count sql.NullInt64  `db:"count"`
		}
		switch err := tx.Get(&row, "SELECT name, count FROM sock WHERE sock_id = ?", l.ID); err {
		case nil:
			shortage.Name = row.Name.String
			if row.Count.Int64 > 0 {
				shortage.Available = int(row.Count.Int64)
			}
		case sql.ErrNoRows:
			// Unknown sock: nothing available.
		default:
			inv.logger.Log("database error", err)
			return Reservation{}, ErrDBConnection
		}
		shortages = append(shortages, shortage)
	}
	if len(shortages) > 0 {
		return Reservation{}, ErrInsufficientStock{Shortages: shortages}
	}
	if err := tx.Commit(); err != nil {
		inv.logger.Log("database error", err)
		return Reservation{}, ErrDBConnection
	}
	return Reservation{Reference: reference, Items: merged}, nil
}

// Release puts back the stock taken by a reservation. It returns true if stock was put back now, false if the
// reservation was already released or does not exist; either way the stock is right afterwards.
func (inv *Inventory) Release(reference string) (bool, error) {
	if !ValidReference(reference) {
		return false, ErrInvalidReservation{"reference must be 1-64 letters, digits, '-' or '_'"}
	}
	if err := inv.EnsureSchema(); err != nil {
		inv.logger.Log("database error", err)
		return false, ErrDBConnection
	}
	tx, err := inv.db.Beginx()
	if err != nil {
		inv.logger.Log("database error", err)
		return false, ErrDBConnection
	}
	defer tx.Rollback()

	// Marking it released is what makes this happen once: a concurrent release matches no row.
	res, err := tx.Exec("UPDATE stock_reservation SET released_at = UTC_TIMESTAMP() WHERE reference = ? AND released_at IS NULL", reference)
	if err != nil {
		inv.logger.Log("database error", err)
		return false, ErrDBConnection
	}
	n, err := res.RowsAffected()
	if err != nil {
		inv.logger.Log("database error", err)
		return false, ErrDBConnection
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE sock JOIN stock_reservation_item i ON i.sock_id = sock.sock_id
		SET sock.count = sock.count + i.quantity WHERE i.reference = ?`, reference); err != nil {
		inv.logger.Log("database error", err)
		return false, ErrDBConnection
	}
	if err := tx.Commit(); err != nil {
		inv.logger.Log("database error", err)
		return false, ErrDBConnection
	}
	return true, nil
}

func (inv *Inventory) find(reference string) (Reservation, error) {
	var head struct {
		Released bool `db:"released"`
	}
	if err := inv.db.Get(&head, "SELECT released_at IS NOT NULL AS released FROM stock_reservation WHERE reference = ?", reference); err != nil {
		return Reservation{}, err
	}
	var items []StockLine
	if err := inv.db.Select(&items, "SELECT sock_id AS id, quantity FROM stock_reservation_item WHERE reference = ? ORDER BY sock_id", reference); err != nil {
		return Reservation{}, err
	}
	return Reservation{Reference: reference, Items: items, Released: head.Released}, nil
}

// StockLevel is the stock of one sock.
type StockLevel struct {
	ID    string `json:"id" db:"id"`
	Name  string `json:"name" db:"name"`
	Count int    `json:"count" db:"count"`
}

// MaxStock bounds a stock level set by an administrator.
const MaxStock = 1000000

// Levels lists the stock of every sock.
func (inv *Inventory) Levels() ([]StockLevel, error) {
	levels := []StockLevel{}
	if err := inv.db.Select(&levels, "SELECT sock_id AS id, COALESCE(name, '') AS name, COALESCE(count, 0) AS count FROM sock ORDER BY name"); err != nil {
		inv.logger.Log("database error", err)
		return nil, ErrDBConnection
	}
	return levels, nil
}

// SetLevel sets a sock's stock to count (stock taken by held reservations is already out of count).
func (inv *Inventory) SetLevel(id string, count int) (StockLevel, error) {
	if count < 0 || count > MaxStock {
		return StockLevel{}, ErrInvalidReservation{"count must be between 0 and 1000000"}
	}
	res, err := inv.db.Exec("UPDATE sock SET count = ? WHERE sock_id = ?", count, id)
	if err != nil {
		inv.logger.Log("database error", err)
		return StockLevel{}, ErrDBConnection
	}
	return inv.afterUpdate(res, id)
}

// AdjustLevel adds delta (which may be negative) to a sock's stock, atomically, so it is safe while orders are
// taking stock. It refuses to take the level below zero or above MaxStock.
func (inv *Inventory) AdjustLevel(id string, delta int) (StockLevel, error) {
	if delta == 0 || delta < -MaxStock || delta > MaxStock {
		return StockLevel{}, ErrInvalidReservation{"delta must be a non-zero whole number between -1000000 and 1000000"}
	}
	res, err := inv.db.Exec("UPDATE sock SET count = COALESCE(count, 0) + ? WHERE sock_id = ? AND COALESCE(count, 0) + ? BETWEEN 0 AND ?",
		delta, id, delta, MaxStock)
	if err != nil {
		inv.logger.Log("database error", err)
		return StockLevel{}, ErrDBConnection
	}
	n, err := res.RowsAffected()
	if err != nil {
		inv.logger.Log("database error", err)
		return StockLevel{}, ErrDBConnection
	}
	if n == 0 {
		level, err := inv.level(id)
		if err != nil {
			return StockLevel{}, err
		}
		return level, ErrInvalidReservation{"that change would take the stock below 0 or above 1000000"}
	}
	return inv.level(id)
}

func (inv *Inventory) afterUpdate(res sql.Result, id string) (StockLevel, error) {
	if _, err := res.RowsAffected(); err != nil {
		inv.logger.Log("database error", err)
		return StockLevel{}, ErrDBConnection
	}
	return inv.level(id)
}

func (inv *Inventory) level(id string) (StockLevel, error) {
	var l StockLevel
	switch err := inv.db.Get(&l, "SELECT sock_id AS id, COALESCE(name, '') AS name, COALESCE(count, 0) AS count FROM sock WHERE sock_id = ?", id); err {
	case nil:
		return l, nil
	case sql.ErrNoRows:
		return StockLevel{}, ErrNotFound
	default:
		inv.logger.Log("database error", err)
		return StockLevel{}, ErrDBConnection
	}
}
