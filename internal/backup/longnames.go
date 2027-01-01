package backup

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A Linux staging filesystem enforces NAME_MAX (255 bytes per component),
// while an SMB share can expose valid UTF-8 components longer than that.
// Staging therefore uses a reversible representation for such components:
//
//	~bh1.<sequence>.<total>.<base64url chunk>
//
// A long original component becomes a chain of synthetic directory components
// followed by the final file/directory component. Each synthetic component is
// well below NAME_MAX. Ordinary source names are stored unchanged; genuine
// source names beginning with the reserved prefix are encoded too, so decoding
// is unambiguous. The snapshot manifest records the encoding version, leaving
// old snapshots (and local/direct snapshots) untouched.
const (
	nameEncodingNone   = ""
	nameEncodingLongV1 = "bh-long-v1"

	longComponentPrefix   = "~bh1."
	longComponentMaxBytes = 255
	longChunkEncodedBytes = 220
	maxLongNameChunks     = 100000
)

func validNameEncoding(value string) bool {
	return value == nameEncodingNone || value == nameEncodingLongV1
}

func validateLogicalComponent(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return errors.New("unsafe long-name component")
	}
	return nil
}

func needsLongNameEncoding(name string) bool {
	return len(name) > longComponentMaxBytes || strings.HasPrefix(name, longComponentPrefix)
}

func encodeLongComponent(name string) ([]string, error) {
	if err := validateLogicalComponent(name); err != nil {
		return nil, err
	}
	if !needsLongNameEncoding(name) {
		return []string{name}, nil
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(name))
	total := (len(encoded) + longChunkEncodedBytes - 1) / longChunkEncodedBytes
	if total < 1 || total > maxLongNameChunks {
		return nil, errors.New("filename is too long for reversible staging representation")
	}
	parts := make([]string, 0, total)
	for i := 0; i < total; i++ {
		start := i * longChunkEncodedBytes
		end := min(len(encoded), start+longChunkEncodedBytes)
		part := fmt.Sprintf("%s%d.%d.%s", longComponentPrefix, i+1, total, encoded[start:end])
		if len(part) > longComponentMaxBytes {
			return nil, errors.New("internal long-name chunk exceeds NAME_MAX")
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func parseLongComponent(component string) (seq, total int, payload string, synthetic bool, err error) {
	if !strings.HasPrefix(component, longComponentPrefix) {
		return 0, 0, "", false, nil
	}
	rest := strings.TrimPrefix(component, longComponentPrefix)
	fields := strings.SplitN(rest, ".", 3)
	if len(fields) != 3 || fields[0] == "" || fields[1] == "" || fields[2] == "" {
		return 0, 0, "", true, errors.New("invalid long-name component")
	}
	parsePositive := func(raw string) (int, bool) {
		if raw == "" || raw[0] < '1' || raw[0] > '9' {
			return 0, false
		}
		for _, c := range raw {
			if c < '0' || c > '9' {
				return 0, false
			}
		}
		value, parseErr := strconv.Atoi(raw)
		if parseErr != nil || value < 1 || strconv.Itoa(value) != raw {
			return 0, false
		}
		return value, true
	}
	seq, ok := parsePositive(fields[0])
	if !ok {
		return 0, 0, "", true, errors.New("invalid long-name sequence")
	}
	total, ok = parsePositive(fields[1])
	if !ok || total > maxLongNameChunks {
		return 0, 0, "", true, errors.New("invalid long-name chunk count")
	}
	if len(fields[2]) > longChunkEncodedBytes {
		return 0, 0, "", true, errors.New("long-name chunk exceeds limit")
	}
	for _, c := range fields[2] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return 0, 0, "", true, errors.New("invalid long-name chunk encoding")
		}
	}
	return seq, total, fields[2], true, nil
}

func encodeLogicalRel(encoding, rel string) (string, error) {
	if !validNameEncoding(encoding) {
		return "", errors.New("unsupported snapshot name encoding")
	}
	if rel == "" || rel == "." {
		return ".", nil
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "../") || rel == ".." {
		return "", errors.New("unsafe logical path")
	}
	parts := strings.Split(rel, "/")
	if encoding == nameEncodingNone {
		for _, part := range parts {
			if err := validateLogicalComponent(part); err != nil {
				return "", err
			}
		}
		return rel, nil
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		encoded, err := encodeLongComponent(part)
		if err != nil {
			return "", err
		}
		out = append(out, encoded...)
	}
	return strings.Join(out, "/"), nil
}

// decodePhysicalRel converts a path relative to the snapshot root into the
// original logical path. complete is false for an intermediate synthetic
// directory that is only one chunk of a longer encoded name.
func decodePhysicalRel(encoding, rel string) (string, bool, error) {
	if !validNameEncoding(encoding) {
		return "", false, errors.New("unsupported snapshot name encoding")
	}
	if rel == "" || rel == "." {
		return ".", true, nil
	}
	if encoding == nameEncodingNone {
		if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "../") || rel == ".." {
			return "", false, errors.New("unsafe physical path")
		}
		for _, part := range strings.Split(rel, "/") {
			if err := validateLogicalComponent(part); err != nil {
				return "", false, err
			}
		}
		return rel, true, nil
	}
	if strings.HasPrefix(rel, "/") {
		return "", false, errors.New("unsafe physical path")
	}
	parts := strings.Split(rel, "/")
	out := make([]string, 0, len(parts))
	for i := 0; i < len(parts); {
		part := parts[i]
		if part == "" || part == "." || part == ".." {
			return "", false, errors.New("unsafe physical path")
		}
		if !strings.HasPrefix(part, longComponentPrefix) {
			if err := validateLogicalComponent(part); err != nil {
				return "", false, err
			}
			if len(part) > longComponentMaxBytes {
				return "", false, errors.New("non-canonical long-name component")
			}
			out = append(out, part)
			i++
			continue
		}
		seq, total, payload, synthetic, err := parseLongComponent(part)
		if err != nil || !synthetic {
			if err == nil {
				err = errors.New("invalid long-name component")
			}
			return "", false, err
		}
		if seq != 1 {
			return "", false, errors.New("long-name chain does not start at one")
		}
		if total < 1 || total > maxLongNameChunks {
			return "", false, errors.New("invalid long-name chunk count")
		}
		_ = payload
		if i+total > len(parts) {
			available := len(parts) - i
			var partial strings.Builder
			for j := 0; j < available; j++ {
				s, t, chunk, synthetic, parseErr := parseLongComponent(parts[i+j])
				if parseErr != nil || !synthetic || s != j+1 || t != total {
					return "", false, errors.New("invalid incomplete long-name chain")
				}
				if len(chunk) != longChunkEncodedBytes {
					return "", false, errors.New("invalid incomplete long-name chunk size")
				}
				partial.WriteString(chunk)
			}
			if _, decodeErr := base64.RawURLEncoding.DecodeString(partial.String()); decodeErr != nil {
				return "", false, errors.New("invalid incomplete long-name base64 encoding")
			}
			return "", false, nil
		}
		var joined strings.Builder
		chain := make([]string, total)
		for j := 0; j < total; j++ {
			s, t, chunk, synthetic, parseErr := parseLongComponent(parts[i+j])
			if parseErr != nil || !synthetic || s != j+1 || t != total {
				return "", false, errors.New("invalid long-name chain")
			}
			if j < total-1 && len(chunk) != longChunkEncodedBytes {
				return "", false, errors.New("invalid long-name intermediate chunk size")
			}
			if j == total-1 && (len(chunk) == 0 || len(chunk) > longChunkEncodedBytes) {
				return "", false, errors.New("invalid final long-name chunk size")
			}
			chain[j] = parts[i+j]
			joined.WriteString(chunk)
		}
		raw, decodeErr := base64.RawURLEncoding.DecodeString(joined.String())
		if decodeErr != nil {
			return "", false, errors.New("invalid long-name base64 encoding")
		}
		name := string(raw)
		if err := validateLogicalComponent(name); err != nil {
			return "", false, err
		}
		canonical, encodeErr := encodeLongComponent(name)
		if encodeErr != nil || len(canonical) != total {
			return "", false, errors.New("non-canonical long-name encoding")
		}
		for j := range chain {
			if canonical[j] != chain[j] {
				return "", false, errors.New("non-canonical long-name encoding")
			}
		}
		out = append(out, name)
		i += total
	}
	return strings.Join(out, "/"), true, nil
}
