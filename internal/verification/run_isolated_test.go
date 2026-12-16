package verification

import (
	"encoding/json"
	"strings"
	"testing"
)

// withRunIsolated adds a run_isolated line to the fixture exercise.
func withRunIsolated(manifest, value string) string {
	return strings.Replace(manifest, "        retry_policy: reconciliation_required\n", "        retry_policy: reconciliation_required\n        run_isolated: "+value+"\n", 1)
}

// TestRunIsolatedSchemas pins the optional run_isolated exercise field in both
// manifest schemas: a boolean parses, any other scalar or a repeated key is
// refused at the field's path, and an absent field or false keeps the
// normalized kit, the exercise contract, and the digest byte for byte, while
// true enters all three (component-verification-kit-contract invariants 1
// and 9).
func TestRunIsolatedSchemas(t *testing.T) {
	for _, schema := range []struct{ name, manifest string }{{"schema 1", validManifest}, {"schema 2", validManifestV2}} {
		t.Run(schema.name, func(t *testing.T) {
			parse := func(input string) Exercise {
				t.Helper()
				return parseV2(t, input).Kits[0].Exercises[0]
			}
			absent := parse(schema.manifest)
			unset := parse(withRunIsolated(schema.manifest, "false"))
			set := parse(withRunIsolated(schema.manifest, "true"))
			if absent.RunIsolated || unset.RunIsolated || !set.RunIsolated {
				t.Fatalf("run_isolated parsed as absent=%t false=%t true=%t", absent.RunIsolated, unset.RunIsolated, set.RunIsolated)
			}

			kit := func(input string) (string, string) {
				t.Helper()
				k := parseV2(t, input).Kits[0]
				normalized, err := NormalizeKit(k)
				if err != nil {
					t.Fatal(err)
				}
				digest, err := ContentDigest(k, fixtureTree())
				if err != nil {
					t.Fatal(err)
				}
				return string(normalized), digest
			}
			absentKit, absentDigest := kit(schema.manifest)
			unsetKit, unsetDigest := kit(withRunIsolated(schema.manifest, "false"))
			setKit, setDigest := kit(withRunIsolated(schema.manifest, "true"))
			if unsetKit != absentKit || unsetDigest != absentDigest {
				t.Fatalf("run_isolated: false moved the kit bytes or digest:\n%s\n%s", absentKit, unsetKit)
			}
			if strings.Contains(absentKit, "run_isolated") {
				t.Fatalf("an absent run_isolated reached the normalized kit: %s", absentKit)
			}
			if !strings.Contains(setKit, `"retry_policy":"reconciliation_required","run_isolated":true,"operations"`) {
				t.Fatalf("run_isolated: true is not in contract order: %s", setKit)
			}
			if setDigest == absentDigest {
				t.Fatal("run_isolated: true left the digest unchanged")
			}

			contract := func(e Exercise) string {
				t.Helper()
				b, err := json.Marshal(e)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			if contract(unset) != contract(absent) || !strings.Contains(contract(set), `"run_isolated":true`) {
				t.Fatalf("exercise contract bytes: absent %s, false %s, true %s", contract(absent), contract(unset), contract(set))
			}

			for _, bad := range []struct{ name, input, want string }{
				{"string", withRunIsolated(schema.manifest, `"true"`), "exercises[0].run_isolated:"},
				{"word", withRunIsolated(schema.manifest, "isolated"), "exercises[0].run_isolated:"},
				{"integer", withRunIsolated(schema.manifest, "1"), "exercises[0].run_isolated:"},
				{"duplicate", withRunIsolated(withRunIsolated(schema.manifest, "true"), "false"), "exercises[0].run_isolated: duplicate"},
			} {
				if _, err := Parse(strings.NewReader(bad.input), nil); err == nil || !strings.Contains(err.Error(), bad.want) {
					t.Errorf("%s: got %v, want %q", bad.name, err, bad.want)
				}
			}
		})
	}
}

// TestRunIsolatedStoredContractDecodes reads an exercise contract stored
// before the field existed: it decodes as false and encodes back to the same
// bytes, so a stored subject contract digest still matches.
func TestRunIsolatedStoredContractDecodes(t *testing.T) {
	stored, err := json.Marshal(fixtureManifest(t).Kits[0].Exercises[0])
	if err != nil {
		t.Fatal(err)
	}
	var e Exercise
	if err = json.Unmarshal(stored, &e); err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if e.RunIsolated || string(again) != string(stored) {
		t.Fatalf("stored contract changed: %s -> %s", stored, again)
	}
}
