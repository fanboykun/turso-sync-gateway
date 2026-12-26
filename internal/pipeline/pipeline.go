// Package pipeline checks and rewrites the JSON bodies of /v2/pipeline.
package pipeline

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

// ErrTransactionLeftOpen means the client began a transaction and did not end
// it. All clients of a tenant share one connection in tursodb, so the gateway
// rolls such a transaction back.
var ErrTransactionLeftOpen = errors.New(
	"the request left a transaction open, so it was rolled back; send BEGIN and COMMIT in the same request")

// ErrMalformed wraps every error caused by an invalid request body.
var ErrMalformed = errors.New("malformed pipeline request")

type request struct {
	Baton    *string         `json:"baton"`
	Requests []streamRequest `json:"requests"`
}

type streamRequest struct {
	Type  string `json:"type"`
	Stmt  *stmt  `json:"stmt,omitzero"`
	Batch *batch `json:"batch,omitzero"`
}

type batch struct {
	Steps []step `json:"steps"`
}

type step struct {
	Condition jsontext.Value `json:"condition,omitzero"`
	Stmt      stmt           `json:"stmt"`
}

// stmt lists every field tursodb acts on. Anything else is dropped.
type stmt struct {
	SQL       *string        `json:"sql"`
	Args      jsontext.Value `json:"args,omitzero"`
	NamedArgs jsontext.Value `json:"named_args,omitzero"`
	WantRows  *bool          `json:"want_rows,omitzero"`
}

// Prepare checks all SQL in body with check and returns the body to forward: the decoded
// request encoded afresh, so that tursodb reads exactly what was checked, plus
// a final step that rolls back a transaction left open.
//
// It returns an error wrapping ErrMalformed, or the error of check.
func Prepare(body []byte, check func(sql string) error) ([]byte, error) {
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	for _, r := range req.Requests {
		switch {
		case r.Type == "execute" && r.Stmt != nil && r.Batch == nil:
			if err := r.Stmt.check(check); err != nil {
				return nil, err
			}
		case r.Type == "batch" && r.Batch != nil && r.Stmt == nil:
			for _, s := range r.Batch.Steps {
				if err := s.Stmt.check(check); err != nil {
					return nil, err
				}
			}
		default:
			return nil, fmt.Errorf("%w: unsupported request type %q", ErrMalformed, r.Type)
		}
	}
	req.Requests = append(req.Requests, rollbackIfOpen)
	return json.Marshal(&req)
}

func (s *stmt) check(check func(string) error) error {
	if s.SQL == nil {
		return fmt.Errorf("%w: statement without sql", ErrMalformed)
	}
	return check(*s.SQL)
}

var rollbackIfOpen = func() streamRequest {
	sql, wantRows := "ROLLBACK", false
	return streamRequest{Type: "batch", Batch: &batch{Steps: []step{{
		Condition: jsontext.Value(`{"type":"not","cond":{"type":"is_autocommit"}}`),
		Stmt:      stmt{SQL: &sql, WantRows: &wantRows},
	}}}}
}()

type response struct {
	Baton   *string          `json:"baton"`
	BaseURL *string          `json:"base_url"`
	Results []jsontext.Value `json:"results"`
}

type result struct {
	Type     string `json:"type"`
	Response struct {
		Result struct {
			StepResults []jsontext.Value `json:"step_results"`
			StepErrors  []jsontext.Value `json:"step_errors"`
		} `json:"result"`
	} `json:"response"`
}

// Finish removes the result of the step added by Prepare. It returns
// ErrTransactionLeftOpen if that step had to roll back, unless the response
// already reports an error, which tells the client more.
func Finish(body []byte) ([]byte, error) {
	var resp response
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode tursodb response: %w", err)
	}
	if len(resp.Results) == 0 {
		return nil, errors.New("tursodb response has no results")
	}
	last := len(resp.Results) - 1
	guard, err := decodeResult(resp.Results[last])
	if err != nil {
		return nil, err
	}
	if guard.Type != "ok" || len(guard.Response.Result.StepResults) != 1 {
		return nil, errors.New("tursodb did not run the transaction check")
	}
	resp.Results = resp.Results[:last]

	if guard.anyStepRan() {
		failed := false
		for _, raw := range resp.Results {
			r, err := decodeResult(raw)
			if err != nil {
				return nil, err
			}
			failed = failed || r.failed()
		}
		if !failed {
			return nil, ErrTransactionLeftOpen
		}
	}
	return json.Marshal(&resp)
}

func decodeResult(raw jsontext.Value) (*result, error) {
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decode tursodb result: %w", err)
	}
	return &r, nil
}

func (r *result) anyStepRan() bool {
	return anyNonNull(r.Response.Result.StepResults) || anyNonNull(r.Response.Result.StepErrors)
}

func (r *result) failed() bool {
	return r.Type != "ok" || anyNonNull(r.Response.Result.StepErrors)
}

func anyNonNull(values []jsontext.Value) bool {
	for _, v := range values {
		if v.Kind() != 'n' {
			return true
		}
	}
	return false
}

// Statement is SQL of the gateway itself, which is not checked. Args are int64
// or string.
type Statement struct {
	SQL  string
	Args []any
}

// Script returns a request that runs the statements in order, each only if the
// one before it worked, and rolls back a transaction that is then still open.
func Script(statements ...Statement) ([]byte, error) {
	b := &batch{}
	for i, s := range statements {
		st := step{Stmt: stmt{SQL: &s.SQL}}
		if i > 0 {
			st.Condition = jsontext.Value(fmt.Sprintf(`{"type":"ok","step":%d}`, i-1))
		}
		if len(s.Args) > 0 {
			type value struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			}
			var args []value
			for _, a := range s.Args {
				switch a := a.(type) {
				case int64:
					args = append(args, value{"integer", fmt.Sprint(a)})
				case string:
					args = append(args, value{"text", a})
				default:
					return nil, fmt.Errorf("unsupported argument type %T", a)
				}
			}
			raw, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			st.Stmt.Args = raw
		}
		b.Steps = append(b.Steps, st)
	}
	return json.Marshal(&request{Requests: []streamRequest{{Type: "batch", Batch: b}, rollbackIfOpen}})
}

// ScriptResult returns the first value of the last statement's result, as
// text, or the error of the statement that failed.
func ScriptResult(body []byte) (string, error) {
	var resp struct {
		Results []struct {
			Error    *sqlError `json:"error"`
			Response struct {
				Result struct {
					StepErrors  []*sqlError `json:"step_errors"`
					StepResults []*struct {
						Rows [][]struct {
							Value any `json:"value"`
						} `json:"rows"`
					} `json:"step_results"`
				} `json:"result"`
			} `json:"response"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("decode tursodb response: %w", err)
	}
	if len(resp.Results) == 0 {
		return "", errors.New("tursodb response has no results")
	}
	script := resp.Results[0]
	if script.Error != nil {
		return "", script.Error
	}
	for i, e := range script.Response.Result.StepErrors {
		if e != nil {
			return "", fmt.Errorf("statement %d: %w", i+1, e)
		}
	}
	steps := script.Response.Result.StepResults
	if len(steps) == 0 || steps[len(steps)-1] == nil {
		return "", errors.New("tursodb did not run every statement")
	}
	rows := steps[len(steps)-1].Rows
	if len(rows) == 0 || len(rows[0]) == 0 {
		return "", nil
	}
	return fmt.Sprint(rows[0][0].Value), nil
}

type sqlError struct {
	Message string `json:"message"`
}

func (e *sqlError) Error() string { return e.Message }
