package dsl

import "testing"

// FuzzParseAndValidate feeds arbitrary bytes to the YAML parser and, when the
// input parses, through the validator. The contract: arbitrary input must never
// panic — it is either a parse error or a parsed Workflow that the validator
// can judge. The LEEVE language is user-authored input; a parser panic is a
// denial of service on the control plane.
func FuzzParseAndValidate(f *testing.F) {
	f.Add([]byte("name: nginx-reload\nversion: \"1.0\"\ntarget:\n  type: host\n  query: \"role=web\"\nsteps:\n  - name: reload-nginx\n    action: shell.exec\n    args:\n      cmd: echo hi\n"))
	f.Add([]byte("name: x\nversion: \"1.0\"\ntarget:\n  type: host\n  query: \"role=web\"\nsteps:\n  - name: s\n    action: mysql.query\n    args:\n      sql: SELECT 1\n    rollback:\n      strategy: snapshot\n      snapshot_paths:\n        - /tmp/x\n"))
	f.Add([]byte(""))
	f.Add([]byte("name: [unclosed"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p := NewParser()
		wf, err := p.ParseBytes(data)
		if err != nil {
			return
		}
		if wf == nil {
			t.Fatalf("parser returned (nil, nil) for input %q", data)
		}
		v := NewValidator()
		_ = v.Validate(wf)
		_ = v.ValidateStrict(wf)
	})
}
