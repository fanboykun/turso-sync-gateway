package pipeline

import (
	"errors"
	"strings"
	"testing"

	"github.com/fanboykun/turso-sync-gateway/internal/sqlguard"
)

func TestPrepareForwardsOnlyWhatItChecked(t *testing.T) {
	// The odd-case key is ignored by tursodb and must not decide anything here.
	out, err := Prepare([]byte(`{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"SELECT ?","SQL":"VACUUM","sql_id":4,"args":[{"type":"float","value":1.50}],"want_rows":true}}],"extra":1}`))
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, unwanted := range []string{"VACUUM", "sql_id", "extra"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("forwarded body contains %q: %s", unwanted, got)
		}
	}
	for _, wanted := range []string{`"sql":"SELECT ?"`, `"value":1.50`, `"want_rows":true`, `"sql":"ROLLBACK"`} {
		if !strings.Contains(got, wanted) {
			t.Errorf("forwarded body lacks %q: %s", wanted, got)
		}
	}
}

func TestPrepareRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		refused bool // by the SQL filter, rather than malformed
	}{
		"execute":        {`{"requests":[{"type":"execute","stmt":{"sql":"VACUUM INTO 'x'"}}]}`, true},
		"batch":          {`{"requests":[{"type":"batch","batch":{"steps":[{"stmt":{"sql":"SELECT 1"}},{"stmt":{"sql":"ATTACH 'x' AS y"}}]}}]}`, true},
		"escaped":        {`{"requests":[{"type":"execute","stmt":{"sql":"\u0056ACUUM"}}]}`, true},
		"duplicate key":  {`{"requests":[{"type":"execute","stmt":{"sql":"SELECT 1","sql":"VACUUM"}}]}`, false},
		"both kinds":     {`{"requests":[{"type":"execute","stmt":{"sql":"SELECT 1"},"batch":{"steps":[{"stmt":{"sql":"VACUUM"}}]}}]}`, false},
		"unknown type":   {`{"requests":[{"type":"store_sql","sql":"VACUUM"}]}`, false},
		"no sql":         {`{"requests":[{"type":"execute","stmt":{"sql_id":1}}]}`, false},
		"not json":       {`nope`, false},
		"trailing bytes": {`{"requests":[]}{"requests":[]}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Prepare([]byte(tc.body))
			var refused *sqlguard.RefusedError
			if got := errors.As(err, &refused); err == nil || got != tc.refused {
				t.Fatalf("err = %v, want refused by filter = %v", err, tc.refused)
			}
			if !tc.refused && !errors.Is(err, ErrMalformed) {
				t.Fatalf("err = %v, want ErrMalformed", err)
			}
		})
	}
}

const (
	okResult    = `{"type":"ok","response":{"type":"execute","result":{"rows":[[{"type":"integer","value":"1"}]]}}}`
	errResult   = `{"type":"error","error":{"message":"boom","code":"X"}}`
	guardIdle   = `{"type":"ok","response":{"type":"batch","result":{"step_results":[null],"step_errors":[null]}}}`
	guardFired  = `{"type":"ok","response":{"type":"batch","result":{"step_results":[{}],"step_errors":[null]}}}`
	guardFailed = `{"type":"ok","response":{"type":"batch","result":{"step_results":[null],"step_errors":[{"message":"x"}]}}}`
)

func TestFinish(t *testing.T) {
	body := func(results ...string) []byte {
		return []byte(`{"baton":null,"base_url":null,"results":[` + strings.Join(results, ",") + `]}`)
	}
	out, err := Finish(body(okResult, guardIdle))
	if err != nil || strings.Contains(string(out), "step_results") || !strings.Contains(string(out), okResult) {
		t.Fatalf("clean request: %s, %v", out, err)
	}
	for _, guard := range []string{guardFired, guardFailed} {
		if _, err := Finish(body(okResult, guard)); !errors.Is(err, ErrTransactionLeftOpen) {
			t.Fatalf("open transaction: err = %v", err)
		}
	}
	out, err = Finish(body(errResult, guardFired))
	if err != nil || !strings.Contains(string(out), "boom") {
		t.Fatalf("the SQL error must reach the client: %s, %v", out, err)
	}
	for _, bad := range [][]byte{body(), body(okResult), []byte("x")} {
		if _, err := Finish(bad); err == nil {
			t.Fatalf("Finish(%s) succeeded", bad)
		}
	}
}
