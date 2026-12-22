package singlestore

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const pinGuidance = "DEC-225 forbids editing a shipped migration; add a new numbered file instead. A real exception needs a new decision first."

var (
	pinnedName = regexp.MustCompile(`^[^/\n]+\.sql$`)
	pinnedHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
	pinVersion = regexp.MustCompile(`^([0-9]+)_`)
)

func pinError(subject, reason string) error {
	return fmt.Errorf("%s: %s. %s", subject, reason, pinGuidance)
}

func pinnedVersion(name string) (int, error) {
	match := pinVersion.FindStringSubmatch(name)
	if match == nil {
		return 0, pinError(name, "invalid migration number")
	}
	version, err := strconv.Atoi(match[1])
	if err != nil || version == 0 {
		return 0, pinError(name, "invalid migration number")
	}
	return version, nil
}

// checkPins compares every migration in files with its line in
// migrate_pins.txt (DEC-225; component-persistence). Each line is a file name,
// one space and the SHA-256 of the raw bytes, in order of migration number.
func checkPins(files fs.FS, list []byte) error {
	type pin struct{ name, hash string }
	var pins []pin
	names, versions := map[string]bool{}, map[int]bool{}
	previous := 0
	for i, record := range bytes.SplitAfter(list, []byte("\n")) {
		if len(record) == 0 {
			break // The list ends with a line feed.
		}
		subject := fmt.Sprintf("migrate_pins.txt line %d", i+1)
		line, complete := strings.CutSuffix(string(record), "\n")
		if !complete {
			return pinError(subject, "invalid pin")
		}
		// A file name can hold a space, so the last one separates the hash.
		cut := strings.LastIndexByte(line, ' ')
		if cut < 0 || !pinnedName.MatchString(line[:cut]) || !pinnedHash.MatchString(line[cut+1:]) {
			return pinError(subject, "invalid pin")
		}
		name := line[:cut]
		version, err := pinnedVersion(name)
		if err != nil {
			return err
		}
		if names[name] {
			return pinError(name, "duplicate name")
		}
		if versions[version] {
			return pinError(name, "duplicate version")
		}
		if version <= previous {
			return pinError(name, "out of order")
		}
		names[name], versions[version], previous = true, true, version
		pins = append(pins, pin{name, line[cut+1:]})
	}
	for _, pin := range pins {
		raw, err := fs.ReadFile(files, path.Join("migrations", pin.name))
		if errors.Is(err, fs.ErrNotExist) {
			return pinError(pin.name, "missing pinned file")
		}
		if err != nil {
			return fmt.Errorf("read pinned migration %s: %w", pin.name, err)
		}
		if fmt.Sprintf("%x", sha256.Sum256(raw)) != pin.hash {
			return pinError(pin.name, "checksum changed")
		}
	}
	embedded, err := fs.Glob(files, "migrations/*.sql")
	if err != nil {
		return err
	}
	for _, file := range embedded {
		name := path.Base(file)
		if names[name] {
			continue
		}
		if _, err := pinnedVersion(name); err != nil {
			return err
		}
		raw, err := fs.ReadFile(files, file)
		if err != nil {
			return fmt.Errorf("read unpinned migration %s: %w", name, err)
		}
		return fmt.Errorf("%w Append this line to migrate_pins.txt:\n%s %x\n", pinError(name, "no pin"), name, sha256.Sum256(raw))
	}
	return nil
}

func TestMigrationPins(t *testing.T) {
	list, err := os.ReadFile("migrate_pins.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkPins(migrationFiles, list); err != nil {
		t.Fatal(err)
	}

	lines := strings.SplitAfter(strings.TrimSuffix(string(list), "\n"), "\n")
	lines[len(lines)-1] += "\n"
	nameOf := func(i int) string { return lines[i][:strings.LastIndexByte(lines[i], ' ')] }
	hashOf := func(i int) string { return strings.TrimSpace(lines[i][strings.LastIndexByte(lines[i], ' '):]) }
	const (
		// The hash is the output of: printf 'SELECT 1;\n' | sha256sum
		newSQL     = "SELECT 1;\n"
		newSQLHash = "b4e0497804e46e0a0b0b8c31975b062152d551bac49c3c2e80932567b4085dcd"
	)
	policy := func(subject, reason string) string {
		return subject + ": " + reason + ". DEC-225 forbids editing a shipped migration; add a new numbered file instead. A real exception needs a new decision first."
	}
	noPin := func(line string) string {
		name := line[:strings.LastIndexByte(line, ' ')]
		return policy(name, "no pin") + " Append this line to migrate_pins.txt:\n" + line
	}
	write := func(t *testing.T, dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Each case changes a fresh copy of the files and the list. change edits
	// the copied files in dir and returns the list lines. An empty want passes.
	for _, test := range []struct {
		name   string
		change func(t *testing.T, dir string, pins []string) []string
		want   string
	}{
		{"clean copy", func(_ *testing.T, _ string, pins []string) []string { return pins }, ""},
		{"new file with its pin appended", func(t *testing.T, dir string, pins []string) []string {
			write(t, dir, "9999_next file.sql", newSQL)
			return append(pins, "9999_next file.sql "+newSQLHash+"\n")
		}, ""},
		{"flipped byte", func(t *testing.T, dir string, pins []string) []string {
			raw, err := os.ReadFile(filepath.Join(dir, nameOf(3)))
			if err != nil {
				t.Fatal(err)
			}
			raw[len(raw)/2] ^= 1
			write(t, dir, nameOf(3), string(raw))
			return pins
		}, policy(nameOf(3), "checksum changed")},
		{"removed file", func(t *testing.T, dir string, pins []string) []string {
			if err := os.Remove(filepath.Join(dir, nameOf(3))); err != nil {
				t.Fatal(err)
			}
			return pins
		}, policy(nameOf(3), "missing pinned file")},
		{"renamed file", func(t *testing.T, dir string, pins []string) []string {
			if err := os.Rename(filepath.Join(dir, nameOf(3)), filepath.Join(dir, "9999_renamed.sql")); err != nil {
				t.Fatal(err)
			}
			return pins
		}, policy(nameOf(3), "missing pinned file")},
		{"new file without a pin", func(t *testing.T, dir string, pins []string) []string {
			write(t, dir, "9999_next.sql", newSQL)
			return pins
		}, noPin("9999_next.sql " + newSQLHash + "\n")},
		{"removed pin line", func(_ *testing.T, _ string, pins []string) []string {
			return slices.Delete(pins, 3, 4)
		}, noPin(lines[3])},
		{"unnumbered file", func(t *testing.T, dir string, pins []string) []string {
			write(t, dir, "bad.sql", newSQL)
			return pins
		}, policy("bad.sql", "invalid migration number")},
		{"swapped lines", func(_ *testing.T, _ string, pins []string) []string {
			pins[3], pins[4] = pins[4], pins[3]
			return pins
		}, policy(nameOf(3), "out of order")},
		{"repeated line", func(_ *testing.T, _ string, pins []string) []string {
			return slices.Insert(pins, 4, lines[3])
		}, policy(nameOf(3), "duplicate name")},
		{"second name for one number", func(_ *testing.T, _ string, pins []string) []string {
			return slices.Insert(pins, 4, strings.Replace(lines[3], ".sql ", "_other.sql ", 1))
		}, policy(strings.Replace(nameOf(3), ".sql", "_other.sql", 1), "duplicate version")},
		{"unnumbered pin", func(_ *testing.T, _ string, pins []string) []string {
			return slices.Insert(pins, 3, "bad.sql "+newSQLHash+"\n")
		}, policy("bad.sql", "invalid migration number")},
		{"pin numbered zero", func(_ *testing.T, _ string, pins []string) []string {
			return slices.Insert(pins, 0, "000_zero.sql "+newSQLHash+"\n")
		}, policy("000_zero.sql", "invalid migration number")},
		{"extra hash", func(_ *testing.T, _ string, pins []string) []string {
			pins[3] = nameOf(3) + " " + hashOf(3) + " " + hashOf(3) + "\n"
			return pins
		}, policy("migrate_pins.txt line 4", "invalid pin")},
		{"bad hex", func(_ *testing.T, _ string, pins []string) []string {
			pins[3] = nameOf(3) + " g" + hashOf(3)[1:] + "\n"
			return pins
		}, policy("migrate_pins.txt line 4", "invalid pin")},
		{"blank line", func(_ *testing.T, _ string, pins []string) []string {
			return slices.Insert(pins, 3, "\n")
		}, policy("migrate_pins.txt line 4", "invalid pin")},
		{"no final line feed", func(_ *testing.T, _ string, pins []string) []string {
			pins[len(pins)-1] = strings.TrimSuffix(pins[len(pins)-1], "\n")
			return pins
		}, policy(fmt.Sprintf("migrate_pins.txt line %d", len(lines)), "invalid pin")},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "migrations")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for i := range lines {
				raw, err := migrationFiles.ReadFile("migrations/" + nameOf(i))
				if err != nil {
					t.Fatal(err)
				}
				write(t, dir, nameOf(i), string(raw))
			}
			pins := test.change(t, dir, slices.Clone(lines))
			got := ""
			if err := checkPins(os.DirFS(root), []byte(strings.Join(pins, ""))); err != nil {
				got = err.Error()
			}
			if got != test.want {
				t.Fatalf("checkPins error:\n got %q\nwant %q", got, test.want)
			}
		})
	}
}

// comparePublishedChecksums names the lowest version whose earlier checksums
// differ, so an added, removed, reordered or substituted entry fails.
func comparePublishedChecksums(got, want map[int][]string) error {
	versions := slices.Collect(maps.Keys(got))
	for version := range want {
		versions = append(versions, version)
	}
	slices.Sort(versions)
	for _, version := range versions {
		gotSums, listed := got[version]
		wantSums, frozen := want[version]
		if listed != frozen || !slices.Equal(gotSums, wantSums) {
			return fmt.Errorf("publishedChecksums: version %d differs; DEC-225: a new exception needs a new decision.", version)
		}
	}
	return nil
}

func TestPublishedChecksums(t *testing.T) {
	// These literals repeat the runner's list on purpose, oldest first.
	want := map[int][]string{
		1:  {"1a9c85919365f9352515e0a069a587ebd953f87587cb31f3cf2fc2e9c0f1ee35", "5379206129045b931fe6ac43b6c5d8ac9f7bc60263f9f17bc704b0a00e6629ff"},
		9:  {"2235143c675191ee33b9f85936be2aabc4b07143b52dba6d59ee17be604095c7"},
		11: {"84b44a7d596372041445c967f847ed245a0f014efc959bd2d8ec4e67a67af978"},
		12: {"c4d4ace68cd3851adfb0b350e54d338b27057d4c5a5e06147606fe91153bab2b"},
		13: {"58fb61353f2df04d39c8ff84c692d756d413d0e95cf7d117fb66a2a3d7f76c1d"},
		14: {"d9d4715e683f74b5bfd9e2379b725377c649342105f5958059f5fc3f068d042b"},
		15: {"29260a61a47487304518fe92cb7ed1b30c0c4e9ea29b46d7e96215130d162d01"},
		23: {"017d008eaa42648d1dad93876ef7512aa8612122bb351c7e0699b7e81b2902ac"},
		24: {"ee062c65e202b7d6cb3bd0193c792b3286dda80ddec095832cf39d17f1916b81"},
		29: {"4cabbd3ca03f66a0ce798afaaac677a7824ebf52f684b4c837272b29e80c8536"},
		37: {"ba16c2cb61b72c697e683faa7568744d8bc52b46382b2df705a5e3fa50bd048e"},
		40: {"c15d529ff645ccac79ae4e9a504adb042d3f7dda8cabb4c3352b4247a9577043"},
	}
	if err := comparePublishedChecksums(publishedChecksums, want); err != nil {
		t.Fatal(err)
	}
	const other = "0000000000000000000000000000000000000000000000000000000000000000"
	for _, test := range []struct {
		name    string
		change  func(sums map[int][]string)
		version int
	}{
		{"added version", func(sums map[int][]string) { sums[2] = []string{other} }, 2},
		{"added version with no checksum", func(sums map[int][]string) { sums[2] = nil }, 2},
		{"removed version", func(sums map[int][]string) { delete(sums, 23) }, 23},
		{"changed count", func(sums map[int][]string) { sums[9] = append(sums[9], other) }, 9},
		{"reversed order", func(sums map[int][]string) { slices.Reverse(sums[1]) }, 1},
		{"substituted checksum", func(sums map[int][]string) { sums[40][0] = other }, 40},
	} {
		t.Run(test.name, func(t *testing.T) {
			sums := map[int][]string{}
			for version, values := range publishedChecksums {
				sums[version] = slices.Clone(values)
			}
			if err := comparePublishedChecksums(sums, want); err != nil {
				t.Fatal(err)
			}
			test.change(sums)
			message := fmt.Sprintf("publishedChecksums: version %d differs; DEC-225: a new exception needs a new decision.", test.version)
			if err := comparePublishedChecksums(sums, want); err == nil || err.Error() != message {
				t.Fatalf("comparePublishedChecksums error = %v, want %q", err, message)
			}
		})
	}
}
