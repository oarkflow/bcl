package bcl

import "testing"

// BenchmarkCompilePolicySkipValidation measures the hot path where the same
// document was already validated: Compile without the validation pass.
func BenchmarkCompilePolicySkipValidation(b *testing.B) {
	opts := &Options{
		AllowEnv:       true,
		SkipValidation: true,
		Env: func(key string) (string, bool) {
			if key == "WORKERS" {
				return "16", true
			}
			return "", false
		},
	}
	for b.Loop() {
		n, err := CompileBytes(benchPolicy, opts)
		if err != nil {
			b.Fatal(err)
		}
		_ = n
	}
}
