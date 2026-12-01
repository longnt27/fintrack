package ingestion

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
)

const confidenceThreshold = 0.72

type features struct {
	Account               string
	Bucket, Hour, Weekday int
	Words                 []string
}

func makeFeatures(p parsed, account string) features {
	amount := int64(p.amount)
	bucket := 0
	for amount >= 10_000_000_000 {
		amount /= 10
		bucket++
	}
	local := p.occurredAt.In(time.FixedZone("ICT", 7*60*60))
	words := strings.FieldsFunc(strings.ToLower(p.description), func(r rune) bool { return !unicode.IsLetter(r) })
	unique := map[string]bool{}
	out := features{Account: account, Bucket: bucket, Hour: local.Hour() / 6, Weekday: int(local.Weekday())}
	for _, word := range words {
		if len(word) < 2 || unique[word] {
			continue
		}
		unique[word] = true
		out.Words = append(out.Words, digest(word)[:16])
		if len(out.Words) == 12 {
			break
		}
	}
	return out
}

type example struct {
	category, detail, party string
	features                features
}

type score struct {
	value      string
	confidence float64
}

func posterior(labels map[string]float64) score {
	var best score
	total := 0.
	for label, weight := range labels {
		total += weight
		if weight > best.confidence || (weight == best.confidence && label < best.value) {
			best = score{label, weight}
		}
	}
	if total != 0 {
		best.confidence = (best.confidence + 0.5) / (total + 0.5*float64(len(labels)+1))
	}
	return best
}

// The extra prior outcome represents an unseen label. Back off from confirmed
// same-counterparty labels to a contextual likelihood and then to global counts.
func predict(history []example, party string, f features, detail bool) score {
	same, contextual, broad := map[string]float64{}, map[string]float64{}, map[string]float64{}
	for _, row := range history {
		label := row.category
		if detail {
			label = row.detail
		}
		if label == "" {
			continue
		}
		broad[label]++
		if party != "" && party == row.party {
			same[label]++
		}
		weight := 1.
		if row.features.Account == f.Account {
			weight *= 2
		}
		if row.features.Hour == f.Hour {
			weight *= 1.5
		}
		if row.features.Weekday == f.Weekday {
			weight *= 1.25
		}
		if row.features.Bucket == f.Bucket {
			weight *= 1.5
		}
		for _, word := range f.Words {
			for _, observed := range row.features.Words {
				if word == observed {
					weight *= 1.3
					break
				}
			}
		}
		if weight > 1 {
			contextual[label] += math.Min(weight, 5) / 2
		}
	}
	for _, group := range []map[string]float64{same, contextual, broad} {
		result := posterior(group)
		if result.value != "" {
			return result
		}
	}
	return score{}
}

func classify(ctx context.Context, tx *sql.Tx, owner, kind, party string, f features) (score, score, error) {
	var ruleCategory, ruleDetail string
	if party != "" {
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(c.id,''),COALESCE(r.detail,'')
            FROM classification_rules r LEFT JOIN categories c ON c.owner=r.owner AND c.id=r.category_id AND c.type=r.kind AND NOT c.is_deleted
            WHERE r.owner=$1 AND r.kind=$2 AND r.counterparty_id=$3`, owner, kind, party).Scan(&ruleCategory, &ruleDetail)
		if err != nil && err != sql.ErrNoRows {
			return score{}, score{}, err
		}
	}
	if ruleCategory != "" && ruleDetail != "" {
		return score{ruleCategory, 1}, score{ruleDetail, 1}, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(c.id,''),COALESCE(f.detail,''),COALESCE(e.counterparty_id::text,''),e.features
        FROM classification_feedback f JOIN transaction_enrichments e ON e.owner=f.owner AND e.transaction_id=f.transaction_id
        JOIN transactions t ON t.creator=f.owner AND t.id=f.transaction_id AND NOT t.is_deleted
        LEFT JOIN categories c ON c.id=f.category_id AND c.owner=f.owner AND c.type=f.kind AND NOT c.is_deleted
        WHERE f.owner=$1 AND f.kind=$2 ORDER BY f.confirmed_at DESC,f.transaction_id LIMIT 2000`, owner, kind)
	if err != nil {
		return score{}, score{}, err
	}
	defer rows.Close()
	history := []example{}
	for rows.Next() {
		var row example
		var raw []byte
		if err := rows.Scan(&row.category, &row.detail, &row.party, &raw); err != nil {
			return score{}, score{}, err
		}
		if err := json.Unmarshal(raw, &row.features); err != nil {
			return score{}, score{}, err
		}
		history = append(history, row)
	}
	if err := rows.Err(); err != nil {
		return score{}, score{}, err
	}
	category, detail := predict(history, party, f, false), predict(history, party, f, true)
	if ruleCategory != "" {
		category = score{ruleCategory, 1}
	}
	if ruleDetail != "" {
		detail = score{ruleDetail, 1}
	}
	return category, detail, nil
}

func encodeFeatures(f features) []byte {
	sort.Strings(f.Words)
	raw, _ := json.Marshal(f)
	return raw
}
