package ingestion

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestBankTemplates(t *testing.T) {
	raw, err := os.ReadFile("testdata/banks.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct{ Provider, Type, Body, Amount string }
	if err = json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures {
		t.Run(f.Type, func(t *testing.T) {
			out, err := parse(f.Provider, f.Body)
			if err != nil || out.eventType != f.Type || out.amount.String() != f.Amount || out.reference == "" || out.occurredAt.IsZero() {
				t.Fatalf("unexpected synthetic parser result: %+v %v", out, err)
			}
			if _, err := parse(f.Provider, "Additional amount 100 VND\n"+f.Body); err == nil {
				t.Fatal("accepted an unsupported template")
			}
		})
	}
	if _, err := parse("cake", strings.ReplaceAll(fixtures[3].Body, "45,000", "45.99")); err == nil {
		t.Fatal("rounded fractional VND")
	}
}

func TestIndependentSmoothedLabels(t *testing.T) {
	f := features{Account: "bank-a", Bucket: 1, Hour: 2, Weekday: 1, Words: []string{"coffee"}}
	history := []example{
		{category: "groceries", detail: "Groceries", party: "market", features: f},
		{category: "cafes", party: "cafe", features: f},
		{category: "cafes", detail: "Coffee", party: "cafe", features: f},
		{category: "cafes", detail: "Coffee", party: "cafe", features: f},
	}
	if got := predict(nil, "cafe", f, false); got.value != "" || got.confidence != 0 {
		t.Fatal(got)
	}
	if got := predict(history, "cafe", f, false); got.value != "cafes" || got.confidence < confidenceThreshold || got.confidence >= 1 {
		t.Fatal(got)
	}
	if got := predict(history, "cafe", f, true); got.value != "Coffee" || got.confidence < confidenceThreshold {
		t.Fatal(got)
	}
	if got := predict(history[:1], "new merchant", f, false); got.value != "groceries" {
		t.Fatal(got)
	}
}
