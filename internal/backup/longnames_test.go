package backup

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

func TestLongNameEncodingRoundTrip(t *testing.T) {
	cyrillic258 := strings.Repeat("я", 127) + ".pdf"
	emoji := strings.Repeat("😀", 100) + ".txt"
	markerShort := "~bh1.1.1.abc"
	markerLong := "~bh1." + strings.Repeat("x", 300)
	cases := []string{
		"plain.txt",
		"папка/файл.txt",
		strings.Repeat("a", 255),
		strings.Repeat("b", 256),
		cyrillic258,
		emoji,
		markerShort,
		markerLong,
		"deep/" + cyrillic258 + "/вложенная-" + strings.Repeat("д", 130) + ".bin",
		string([]byte{0xff, 0xfe, 'a'}),
	}
	for _, logical := range cases {
		physical, err := encodeLogicalRel(nameEncodingLongV1, logical)
		if err != nil {
			t.Fatalf("encode %q: %v", logical, err)
		}
		for _, part := range strings.Split(physical, "/") {
			if len(part) == 0 || len(part) > longComponentMaxBytes {
				t.Fatalf("encoded component %q for %q has length %d", part, logical, len(part))
			}
		}
		decoded, complete, err := decodePhysicalRel(nameEncodingLongV1, physical)
		if err != nil || !complete || decoded != logical {
			t.Fatalf("roundtrip %q via %q: got %q complete=%v err=%v", logical, physical, decoded, complete, err)
		}
		if physical != logical && !strings.HasPrefix(physical, longComponentPrefix) && !strings.Contains(physical, "/"+longComponentPrefix) {
			// Long components must never be silently kept with an oversized name.
			for _, part := range strings.Split(logical, "/") {
				if len(part) > longComponentMaxBytes || strings.HasPrefix(part, longComponentPrefix) {
					t.Fatalf("component %q was not encoded in %q", part, physical)
				}
			}
		}
	}
}

func TestLongNameEncodingNoCollisions(t *testing.T) {
	names := []string{
		"~bh1.1.1.abc",
		"~bh1.1.1.abd",
		"~bh1.1.1.abc/child",
		strings.Repeat("x", 255),
		strings.Repeat("x", 256),
		strings.Repeat("x", 257),
		strings.Repeat("я", 128),
		strings.Repeat("я", 129),
		strings.Repeat("a", 255) + "b",
	}
	seen := map[string]string{}
	for _, name := range names {
		physical, err := encodeLogicalRel(nameEncodingLongV1, name)
		if err != nil {
			t.Fatal(err)
		}
		if previous, exists := seen[physical]; exists {
			t.Fatalf("collision between %q and %q at %q", previous, name, physical)
		}
		seen[physical] = name
	}
	// A long name and a nested path with the same textual prefix must stay distinct.
	a, _ := encodeLogicalRel(nameEncodingLongV1, strings.Repeat("а", 200))
	b, _ := encodeLogicalRel(nameEncodingLongV1, strings.Repeat("а", 200)+"/x")
	if a == b || b != a+"/x" {
		t.Fatalf("path encoding lost boundary: %q vs %q", a, b)
	}
	decoded, complete, err := decodePhysicalRel(nameEncodingLongV1, b)
	if err != nil || !complete || decoded != strings.Repeat("а", 200)+"/x" {
		t.Fatalf("nested long path decode: %q %v %v", decoded, complete, err)
	}
}

func TestLongNameEncodingIncompleteSyntheticDirectories(t *testing.T) {
	name := strings.Repeat("ж", 300)
	parts, err := encodeLongComponent(name)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) < 2 {
		t.Fatalf("expected split component, got %v", parts)
	}
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		decoded, complete, err := decodePhysicalRel(nameEncodingLongV1, prefix)
		if err != nil || complete || decoded != "" {
			t.Fatalf("incomplete chain %d: decoded=%q complete=%v err=%v", i, decoded, complete, err)
		}
	}
	decoded, complete, err := decodePhysicalRel(nameEncodingLongV1, strings.Join(parts, "/"))
	if err != nil || !complete || decoded != name {
		t.Fatalf("complete chain: %q %v %v", decoded, complete, err)
	}
}

func TestLongNameEncodingRejectsMalformedAndUnsafe(t *testing.T) {
	badPhysical := []string{
		"~bh1.1.1.YWJj", // canonical-looking chain for a short normal name ("abc")
		"~bh1.0.1.abc",
		"~bh1.2.2.abc",
		"~bh1.1.2.abc",
		"~bh1.1.1.",
		"~bh1.1.1.abc!",
		"~bh1.1.1." + strings.Repeat("A", longChunkEncodedBytes+1),
		"~bh1.1.2." + strings.Repeat("A", longChunkEncodedBytes) + "/~bh1.3.2.AA",
		"../escape",
		"/absolute",
		"a//b",
	}
	for _, value := range badPhysical {
		if _, complete, err := decodePhysicalRel(nameEncodingLongV1, value); err == nil && complete {
			t.Errorf("accepted malformed physical path %q", value)
		}
	}
	// Valid base64 that decodes to NUL or slash must be rejected as a filename.
	for _, raw := range []string{"a\x00b", "a/b", "..", "."} {
		encoded := encodeLongComponentForTest(t, raw)
		if _, complete, err := decodePhysicalRel(nameEncodingLongV1, encoded); err == nil && complete {
			t.Errorf("accepted decoded unsafe name %q", raw)
		}
	}
	for _, value := range []string{"../x", "/x", "a//b", "a\x00b"} {
		if _, err := encodeLogicalRel(nameEncodingLongV1, value); err == nil {
			t.Errorf("encoded unsafe logical path %q", value)
		}
	}
	if _, _, err := decodePhysicalRel("unknown", "a"); err == nil {
		t.Fatal("accepted unknown encoding")
	}
	if _, err := encodeLogicalRel("unknown", "a"); err == nil {
		t.Fatal("accepted unknown encoding")
	}
}

func encodeLongComponentForTest(t *testing.T, name string) string {
	t.Helper()
	encoded := base64.RawURLEncoding.EncodeToString([]byte(name))
	total := (len(encoded) + longChunkEncodedBytes - 1) / longChunkEncodedBytes
	parts := make([]string, 0, total)
	for i := 0; i < total; i++ {
		start := i * longChunkEncodedBytes
		end := min(len(encoded), start+longChunkEncodedBytes)
		parts = append(parts, fmt.Sprintf("%s%d.%d.%s", longComponentPrefix, i+1, total, encoded[start:end]))
	}
	return strings.Join(parts, "/")
}

func TestLongNameEncodingRejectsNonCanonicalLongAlias(t *testing.T) {
	name := strings.Repeat("я", 127) + ".pdf"
	encoded := base64.RawURLEncoding.EncodeToString([]byte(name))
	if len(encoded) <= longChunkEncodedBytes {
		t.Fatal("fixture name unexpectedly short")
	}
	cut := len(encoded) / 3
	alias := strings.Join([]string{
		"~bh1.1.3." + encoded[:cut],
		"~bh1.2.3." + encoded[cut:2*cut],
		"~bh1.3.3." + encoded[2*cut:],
	}, "/")
	if decoded, complete, err := decodePhysicalRel(nameEncodingLongV1, alias); err == nil || complete || decoded != "" {
		t.Fatalf("accepted non-canonical long alias: %q %v %v", decoded, complete, err)
	}
}

func TestRestoreCheckPlannerAutoSelectsLongNameWithoutRestic(t *testing.T) {
	longRoot := strings.Repeat("я", 127) + ".pdf"
	physical, err := encodeLogicalRel(nameEncodingLongV1, longRoot)
	if err != nil {
		t.Fatal(err)
	}
	entries := []treeEntry{{Path: "/staging/" + physical, Type: "file", Size: 1234}}
	got, size, err := planRestoreCheckEncoded(func(visit func(treeEntry) error) error {
		for _, entry := range entries {
			if err := visit(entry); err != nil {
				return err
			}
		}
		return nil
	}, "/staging", nameEncodingLongV1, "")
	if err != nil || len(got) != 1 || size != 1234 || got[0].LogicalPath != longRoot {
		t.Fatalf("auto planner long selection: %+v size=%d err=%v", got, size, err)
	}
}

func TestLegacyNameEncodingIsIdentity(t *testing.T) {
	for _, value := range []string{".", "plain.txt", "folder/файл.txt", "~bh1.1.1.abc"} {
		physical, err := encodeLogicalRel(nameEncodingNone, value)
		if err != nil || physical != value {
			t.Fatalf("legacy encode %q: %q %v", value, physical, err)
		}
		decoded, complete, err := decodePhysicalRel(nameEncodingNone, value)
		if err != nil || !complete || decoded != value {
			t.Fatalf("legacy decode %q: %q %v %v", value, decoded, complete, err)
		}
	}
	if _, _, err := decodePhysicalRel(nameEncodingNone, "../x"); err == nil {
		t.Fatal("legacy decode accepted traversal")
	}
}
