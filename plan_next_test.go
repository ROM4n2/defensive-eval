package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const orderPlan = `{"schema_version":"eval/1","seed":3,"repeats":2,"cells":[{"task":{"domain":"order/1","input":"订单","constraints":["readonly"]},"assessment":{"rule":"state/1"},"subject":{"adapter":"cli:abc","roles":["worker"]},"binding":{"entry":"manual","timeout_ms":30,"environment":"sandbox","max_nano_usd":"0"}}]}`

func planJSON(t *testing.T, raw string) ([]byte, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	err := run([]string{"plan", p}, &b, io.Discard)
	return b.Bytes(), err
}
func TestCLIPlanIdentityVNext(t *testing.T) {
	type cell struct{ TaskID, AssessmentID, SubjectID, ID string }
	type result struct {
		ID    string
		Cells []cell
	}
	read := func(raw string) result {
		data, err := planJSON(t, raw)
		if err != nil {
			t.Fatal(err)
		}
		var p result
		if err := json.Unmarshal(data, &p); err != nil || len(p.Cells) != 1 || p.ID == "" {
			t.Fatalf("bad plan %s", data)
		}
		return p
	}
	a := read(orderPlan)
	b := read(strings.Replace(orderPlan, "manual", "auto", 1))
	c := read(strings.Replace(orderPlan, "state/1", "state/2", 1))
	if a.Cells[0].TaskID == "" || a.Cells[0].TaskID != b.Cells[0].TaskID || a.Cells[0].TaskID != c.Cells[0].TaskID || a.Cells[0].AssessmentID == c.Cells[0].AssessmentID || a.Cells[0].ID == b.Cells[0].ID || a.ID == b.ID {
		t.Fatal("revision boundaries leaked")
	}
	for _, bad := range []string{strings.Replace(orderPlan, "订单", `\ud800`, 1), strings.Replace(orderPlan, `"seed":3`, `"seed":1,"seed":3`, 1), strings.Replace(orderPlan, `"0"`, `"9223372036854775808"`, 1), strings.Replace(orderPlan, "eval/1", "eval/99", 1)} {
		if _, err := planJSON(t, bad); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestCLIPlanSuiteMatrix(t *testing.T) {
	tasks := []map[string]any{}
	for _, id := range []string{"1", "2", "3", "4"} {
		tasks = append(tasks, map[string]any{"id": id, "pool": "dev", "category": "fix", "task": map[string]string{"domain": "order", "input": id}, "assessment": map[string]string{"rule": "check"}})
	}
	matrix := map[string]any{"systems": []any{map[string]string{"adapter": "a"}, map[string]string{"adapter": "b"}}, "models": []string{"m1"}, "repeats": 3, "binding": map[string]any{"timeout_ms": 3000, "max_nano_usd": "10", "environment": "box", "price": "fixed"}}
	selector := map[string]any{"pool": "dev"}
	req := map[string]any{"schema_version": "matrix/1", "catalog": tasks, "selector": selector, "matrix": matrix}
	check := func(n int) {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := planJSON(t, string(raw))
		if n == 0 {
			if err == nil {
				t.Fatal("invalid selection accepted")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Estimate struct {
				Trials     int
				MaxNanoUSD string
				DurationMS *int64
			}
		}
		if err := json.Unmarshal(data, &got); err != nil || got.Estimate.Trials != n || got.Estimate.MaxNanoUSD != strconv.Itoa(n*10) || got.Estimate.DurationMS != nil {
			t.Fatalf("wrong forecast: %+v %v", got, err)
		}
	}
	check(24)
	matrix["models"] = []string{"m1", "m2"}
	check(48)
	matrix["models"] = []string{"m1", "m1"}
	check(0)
	matrix["models"] = []string{"m1"}
	matrix["only"] = []string{"a"}
	selector["ids"] = []string{"1"}
	check(3)
	selector["ids"] = []string{"absent"}
	check(0)
	selector["pool"] = "holdout"
	tasks[0]["pool"] = "holdout"
	selector["ids"] = []string{"1"}
	check(0)
	selector["pool"] = "dev"
	selector["ids"] = []string{"2"}
	matrix["binding"].(map[string]any)["max_nano_usd"] = "9223372036854775807"
	check(0)
}
