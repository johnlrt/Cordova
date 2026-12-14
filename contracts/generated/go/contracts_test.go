package contracts_test

import (
	"encoding/json"
	"testing"

	"github.com/johnlrt/deliciouscow/contracts/generated/go"
)

func TestMoneyStrictnessAndBounds(t *testing.T) {
	valid := []string{"0", "1", "95", "999", "9007199254740993", "9000000000000000000"}
	for _, v := range valid {
		var m contracts.Money
		raw, _ := json.Marshal(v)
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("expected valid money %q, got err=%v", v, err)
		}
		if _, err := m.Int64(); err != nil {
			t.Fatalf("expected Int64() success for %q: %v", v, err)
		}
	}

	invalidJSON := []string{"123", "0.5", `"-1"`, `"-0"`, `"01"`, `"9000000000000000001"`, `"1e5"`}
	for _, raw := range invalidJSON {
		var m contracts.Money
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			t.Fatalf("expected error unmarshaling invalid money %s", raw)
		}
	}

	var sm contracts.SignedMoney
	if err := json.Unmarshal([]byte(`"-0"`), &sm); err == nil {
		t.Fatalf("expected -0 rejection for SignedMoney")
	}
	if err := json.Unmarshal([]byte(`"-9500000000000"`), &sm); err != nil {
		t.Fatalf("expected valid negative SignedMoney: %v", err)
	}
}

func TestStrictJSONDuplicateKeys(t *testing.T) {
	var dst struct {
		A int `json:"a"`
	}
	if err := contracts.DecodeStrictJSON([]byte(`{"a":1,"a":2}`), 1024, &dst); err == nil {
		t.Fatalf("expected duplicate JSON key rejection")
	}
	if err := contracts.DecodeStrictJSON([]byte(`{"a":1,"b":2}`), 1024, &dst); err == nil {
		t.Fatalf("expected unknown JSON field rejection")
	}
	if err := contracts.DecodeStrictJSON([]byte(`{"a":1} {"a":2}`), 1024, &dst); err == nil {
		t.Fatalf("expected trailing JSON rejection")
	}
	if err := contracts.DecodeStrictJSON([]byte(`{"a":1}`), 1024, &dst); err != nil || dst.A != 1 {
		t.Fatalf("expected valid strict JSON decode, got err=%v dst=%+v", err, dst)
	}
}
