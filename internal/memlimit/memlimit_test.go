package memlimit

import "testing"

func TestApply(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		want    int64
		wantErr bool
	}{
		{"unset", nil, 0, false},
		{"128 MiB limit gets 90%", map[string]string{EnvLimitBytes: "134217728"}, 120795956, false},
		{"explicit GOMEMLIMIT wins", map[string]string{EnvLimitBytes: "134217728", "GOMEMLIMIT": "100MiB"}, 0, false},
		{"GOMEMLIMIT=off is the operator's choice", map[string]string{EnvLimitBytes: "134217728", "GOMEMLIMIT": "off"}, 0, false},
		{"surrounding space", map[string]string{EnvLimitBytes: " 1000 "}, 900, false},
		{"not a number", map[string]string{EnvLimitBytes: "128Mi"}, 0, true},
		{"zero", map[string]string{EnvLimitBytes: "0"}, 0, true},
		{"negative", map[string]string{EnvLimitBytes: "-5"}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var set int64 = -1
			got, err := Apply(func(k string) string { return tc.env[k] }, func(v int64) int64 { set = v; return 0 })
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("Apply = %d, want %d", got, tc.want)
			}
			if tc.want == 0 && set != -1 {
				t.Fatalf("set the runtime limit to %d, want it untouched", set)
			}
			if tc.want != 0 && set != tc.want {
				t.Fatalf("runtime limit set to %d, want %d", set, tc.want)
			}
		})
	}
}
