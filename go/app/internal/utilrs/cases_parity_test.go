package utilrs

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type recordedCase struct {
	Fn        string            `json:"fn"`
	Args      []json.RawMessage `json:"args"`
	OK        *json.RawMessage  `json:"ok"`
	Error     *string           `json:"error"`
	ErrorType *string           `json:"error_type"`
}

func TestRecordedUtilRSCasesParity(t *testing.T) {
	casesPath := filepath.Join("..", "..", "..", "..", "rust", "util-rs", "cases.jsonl")
	f, err := os.Open(casesPath)
	if err != nil {
		t.Skipf("skipping util-rs recorded cases parity: unable to read %s: %v", casesPath, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	total := 0
	passed := 0
	counts := map[string]int{}
	lineNo := 0

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var tc recordedCase
		if err := json.Unmarshal([]byte(line), &tc); err != nil {
			t.Fatalf("line %d: failed to parse JSONL case: %v", lineNo, err)
		}
		if (tc.OK == nil) == (tc.Error == nil) {
			t.Fatalf("line %d (%s): expected exactly one of ok or error", lineNo, tc.Fn)
		}

		args := make([]any, len(tc.Args))
		for i, raw := range tc.Args {
			v, err := FromJSON[any](string(raw))
			if err != nil {
				t.Fatalf("line %d (%s): failed to decode arg[%d] %s: %v", lineNo, tc.Fn, i, string(raw), err)
			}
			args[i] = v
		}

		total++
		counts[tc.Fn]++
		caseOK := true

		switch tc.Fn {
		case "formatSlug":
			if len(args) != 1 {
				t.Errorf("line %d: formatSlug expected 1 arg, got %d", lineNo, len(args))
				continue
			}
			got, callErr := FormatSlug(args[0])
			if tc.Error != nil {
				wantErr := *tc.Error
				if tc.ErrorType != nil && *tc.ErrorType != "" {
					wantErr = *tc.ErrorType + ": " + wantErr
				}
				if callErr == nil {
					t.Errorf("line %d: FormatSlug(%s) = %q, want error %q", lineNo, string(tc.Args[0]), got, wantErr)
					caseOK = false
				} else if callErr.Error() != wantErr {
					t.Errorf("line %d: FormatSlug(%s) error = %q, want %q", lineNo, string(tc.Args[0]), callErr.Error(), wantErr)
					caseOK = false
				}
			} else {
				var want string
				if err := json.Unmarshal(*tc.OK, &want); err != nil {
					t.Fatalf("line %d: formatSlug ok is not string (%s): %v", lineNo, string(*tc.OK), err)
				}
				if callErr != nil {
					t.Errorf("line %d: FormatSlug(%s) unexpected error %v, want %q", lineNo, string(tc.Args[0]), callErr, want)
					caseOK = false
				} else if got != want {
					t.Errorf("line %d: FormatSlug(%s) = %q, want %q", lineNo, string(tc.Args[0]), got, want)
					caseOK = false
				}
				if s, isStr := args[0].(string); isStr {
					if gotStr := FormatSlugStr(s); gotStr != want {
						t.Errorf("line %d: FormatSlugStr(%q) = %q, want %q", lineNo, s, gotStr, want)
						caseOK = false
					}
				}
			}

		case "validateEmail":
			if len(args) != 1 {
				t.Errorf("line %d: validateEmail expected 1 arg, got %d", lineNo, len(args))
				continue
			}
			if tc.Error != nil {
				t.Errorf("line %d: unexpected error expectation for validateEmail: %q", lineNo, *tc.Error)
				continue
			}
			var want bool
			if err := json.Unmarshal(*tc.OK, &want); err != nil {
				t.Fatalf("line %d: validateEmail ok is not bool (%s): %v", lineNo, string(*tc.OK), err)
			}
			if got := ValidateEmail(args[0]); got != want {
				t.Errorf("line %d: ValidateEmail(%s) = %v, want %v", lineNo, string(tc.Args[0]), got, want)
				caseOK = false
			}
			if s, isStr := args[0].(string); isStr {
				if gotStr := ValidateEmailStr(s); gotStr != want {
					t.Errorf("line %d: ValidateEmailStr(%q) = %v, want %v", lineNo, s, gotStr, want)
					caseOK = false
				}
			}

		case "validatePassword":
			if len(args) != 1 {
				t.Errorf("line %d: validatePassword expected 1 arg, got %d", lineNo, len(args))
				continue
			}
			if tc.Error != nil {
				t.Errorf("line %d: unexpected error expectation for validatePassword: %q", lineNo, *tc.Error)
				continue
			}
			var want bool
			if err := json.Unmarshal(*tc.OK, &want); err != nil {
				t.Fatalf("line %d: validatePassword ok is not bool (%s): %v", lineNo, string(*tc.OK), err)
			}
			if got := ValidatePassword(args[0]); got != want {
				t.Errorf("line %d: ValidatePassword(%s) = %v, want %v", lineNo, string(tc.Args[0]), got, want)
				caseOK = false
			}
			if s, isStr := args[0].(string); isStr {
				if gotStr := ValidatePasswordStr(s); gotStr != want {
					t.Errorf("line %d: ValidatePasswordStr(%q) = %v, want %v", lineNo, s, gotStr, want)
					caseOK = false
				}
			}

		case "validateConfirmPassword":
			if len(args) != 2 {
				t.Errorf("line %d: validateConfirmPassword expected 2 args, got %d", lineNo, len(args))
				continue
			}
			if tc.Error != nil {
				t.Errorf("line %d: unexpected error expectation for validateConfirmPassword: %q", lineNo, *tc.Error)
				continue
			}
			var want bool
			if err := json.Unmarshal(*tc.OK, &want); err != nil {
				t.Fatalf("line %d: validateConfirmPassword ok is not bool (%s): %v", lineNo, string(*tc.OK), err)
			}
			if got := ValidateConfirmPassword(args[0], args[1]); got != want {
				t.Errorf("line %d: ValidateConfirmPassword(%s, %s) = %v, want %v", lineNo, string(tc.Args[0]), string(tc.Args[1]), got, want)
				caseOK = false
			}

		default:
			t.Errorf("line %d: unsupported recorded function %q", lineNo, tc.Fn)
			caseOK = false
		}

		if caseOK {
			passed++
		}
	}

	if err := scanner.Err(); err != nil {
		t.Fatalf("error reading %s: %v", casesPath, err)
	}
	if total == 0 {
		t.Fatalf("no recorded cases found in %s", casesPath)
	}
	t.Logf(
		"replayed %d/%d util-rs cases (formatSlug=%d, validateEmail=%d, validatePassword=%d, validateConfirmPassword=%d)",
		passed, total,
		counts["formatSlug"], counts["validateEmail"], counts["validatePassword"], counts["validateConfirmPassword"],
	)
}
