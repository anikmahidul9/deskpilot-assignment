package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"deskpilot/internal/models"
)

// ListAllOrderIDs returns an immutable lookup of the authoritative order catalog.
func (s *Store) ListAllOrderIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT order_id FROM orders`)
	if err != nil {
		return nil, fmt.Errorf("list order ids: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan order id: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// RemainingRefundBDT computes currently refundable amount outside a transaction
// (used for initial evaluation; CreateActionIntent re-checks under a row lock).
func (s *Store) RemainingRefundBDT(ctx context.Context, orderID string) (int64, error) {
	var paid, initial, reserved int64
	err := s.pool.QueryRow(ctx, `
		SELECT o.paid_bdt, o.initially_refunded_bdt,
		       COALESCE((SELECT SUM(a.amount_bdt) FROM actions a
		                 WHERE a.order_id = o.order_id AND a.action = 'refund'
		                   AND a.state IN ('pending','executing','unknown','succeeded')), 0)
		FROM orders o WHERE o.order_id = $1`, orderID).Scan(&paid, &initial, &reserved)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("remaining refund: %w", err)
	}
	rem := paid - initial - reserved
	if rem < 0 {
		rem = 0
	}
	return rem, nil
}

// HasActiveNonRefundAction checks for an existing active/completed non-refund
// action on an order (duplicate semantic action guard).
func (s *Store) HasActiveNonRefundAction(ctx context.Context, orderID, action string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM actions
			WHERE order_id = $1 AND action = $2
			  AND state IN ('pending','executing','unknown','succeeded','needs_review')
		)`, orderID, action).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check active action: %w", err)
	}
	return exists, nil
}

// GetOrder returns authoritative order data.
func (s *Store) GetOrder(ctx context.Context, orderID string) (models.Order, error) {
	var o models.Order
	err := s.pool.QueryRow(ctx, `
		SELECT order_id, customer_id, paid_bdt, initially_refunded_bdt, status, delivered_at
		FROM orders WHERE order_id = $1`, orderID).Scan(
		&o.OrderID, &o.CustomerID, &o.PaidBDT, &o.InitiallyRefundedBDT, &o.Status, &o.DeliveredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.Order{}, ErrNotFound
	}
	if err != nil {
		return models.Order{}, fmt.Errorf("get order %s: %w", orderID, err)
	}
	return o, nil
}

// GetOrdersByCustomer returns all orders owned by a customer (sorted).
func (s *Store) GetOrdersByCustomer(ctx context.Context, customerID string) ([]models.Order, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT order_id, customer_id, paid_bdt, initially_refunded_bdt, status, delivered_at
		FROM orders WHERE customer_id = $1 ORDER BY order_id`, customerID)
	if err != nil {
		return nil, fmt.Errorf("get orders for %s: %w", customerID, err)
	}
	defer rows.Close()
	out := []models.Order{}
	for rows.Next() {
		var o models.Order
		if err := rows.Scan(&o.OrderID, &o.CustomerID, &o.PaidBDT, &o.InitiallyRefundedBDT, &o.Status, &o.DeliveredAt); err != nil {
			return nil, fmt.Errorf("scan order: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// LockOrderAndRemaining locks the order row inside tx and computes the remaining
// refundable BDT. Pending/executing/unknown/succeeded refunds are all reserved so
// concurrent requests can never collectively exceed paid_bdt.
func LockOrderAndRemaining(ctx context.Context, tx pgx.Tx, orderID string) (models.Order, int64, error) {
	var o models.Order
	err := tx.QueryRow(ctx, `
		SELECT order_id, customer_id, paid_bdt, initially_refunded_bdt, status, delivered_at
		FROM orders WHERE order_id = $1 FOR UPDATE`, orderID).Scan(
		&o.OrderID, &o.CustomerID, &o.PaidBDT, &o.InitiallyRefundedBDT, &o.Status, &o.DeliveredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.Order{}, 0, ErrNotFound
	}
	if err != nil {
		return models.Order{}, 0, fmt.Errorf("lock order %s: %w", orderID, err)
	}
	var reserved int64
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_bdt), 0)
		FROM actions
		WHERE order_id = $1 AND action = 'refund'
		  AND state IN ('pending', 'executing', 'unknown', 'succeeded')`, orderID).Scan(&reserved)
	if err != nil {
		return models.Order{}, 0, fmt.Errorf("sum reserved refunds: %w", err)
	}
	remaining := o.PaidBDT - o.InitiallyRefundedBDT - reserved
	if remaining < 0 {
		remaining = 0
	}
	return o, remaining, nil
}

// HasActiveNonRefundAction detects duplicate semantic cancel/address actions on
// the same order. Must be called inside a transaction that locks the order row.
func HasActiveNonRefundAction(ctx context.Context, tx pgx.Tx, orderID, action string) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM actions
			WHERE order_id = $1 AND action = $2
			  AND state IN ('pending', 'executing', 'unknown', 'succeeded', 'needs_review')
		)`, orderID, action).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check duplicate action: %w", err)
	}
	return exists, nil
}
