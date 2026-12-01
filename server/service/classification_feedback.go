package service

import (
	"context"
	"database/sql"

	"fintrack/server/model"
)

// Each label is confirmed separately. Saving an unrelated field cannot turn a
// prediction into a training example.
func saveClassificationFeedback(ctx context.Context, tx *sql.Tx, old, v model.Transaction) error {
	if old.Ingestion == nil {
		return nil
	}
	if v.Type == "transfer" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM classification_feedback WHERE owner=$1 AND transaction_id=$2`, v.Creator, v.ID.Hex()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE transaction_enrichments SET needs_review=false WHERE owner=$1 AND transaction_id=$2`, v.Creator, v.ID.Hex())
		return err
	}
	categoryChanged := old.Category != v.Category
	detailChanged := v.Detail != nil && old.DetailValue() != v.DetailValue()
	if !categoryChanged && !detailChanged {
		return nil
	}
	var category, detail any
	if categoryChanged {
		// Uncategorized represents a missing label.
		if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN name='Uncategorized' THEN NULL ELSE id END FROM categories WHERE owner=$1 AND id=$2`, v.Creator, v.Category.Hex()).Scan(&category); err != nil {
			return err
		}
	}
	if detailChanged && v.DetailValue() != "" {
		detail = v.DetailValue()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO classification_feedback(owner,transaction_id,kind,category_id,detail)
        VALUES($1,$2,$3,$4,$5) ON CONFLICT (owner,transaction_id) DO UPDATE SET
        kind=excluded.kind, category_id=CASE WHEN $6 OR classification_feedback.kind<>excluded.kind THEN excluded.category_id ELSE classification_feedback.category_id END,
        detail=CASE WHEN $7 OR classification_feedback.kind<>excluded.kind THEN excluded.detail ELSE classification_feedback.detail END,
        confirmed_at=now()`, v.Creator, v.ID.Hex(), v.Type, category, detail, categoryChanged, detailChanged); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE transaction_enrichments e SET needs_review=
        ((e.category_confidence<0.72 OR $3) AND f.category_id IS NULL) OR ((e.detail_confidence<0.72 OR $4) AND f.detail IS NULL)
        FROM classification_feedback f WHERE e.owner=$1 AND e.transaction_id=$2 AND f.owner=e.owner AND f.transaction_id=e.transaction_id`,
		v.Creator, v.ID.Hex(), categoryChanged, detailChanged)
	return err
}
