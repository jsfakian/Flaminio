package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"github.com/flaminio/flaminio/pkg/pki"
)

const enrollUsage = `usage: flaminio-meta enroll-store begin|inventory|bind|item|correct|verify|activate|status --operation UUID ...
  Enrollment commands require mutual TLS administrator credentials. JSON bind/correct files are at most 256KiB.
  begin     --evidence-sha256 HEX --binary-inventory-sha256 HEX --expected-mode-revision N [--active-profiles 0[,3]]
  inventory --expected-revision N [--cursor KEY] [--limit 1..16]
  bind      --expected-revision N --inventory-generation N --batch UUID --file PATH
  item      --item-key KEY
  correct   --expected-revision N --inventory-generation N --correction UUID
            --expected-current-revision N --expected-current-hash HEX --expected-conversion-revision N --file PATH
  verify    --expected-revision N [--cursor KEY] [--limit 1..16]
  activate  --expected-revision N --inventory-generation N --inventory-sha256 HEX --verify-sha256 HEX --binary-inventory-sha256 HEX
  status
  bind may take only the first of its bindings: go on from the returned status.enrollCursor.
  KEY is a returned nextCursor or item key, as printed. A HEX digest may also be given as printed.
  --active-profiles defaults to 0. Profiles 1, 2 and 4 refuse. A new database starts LEGACY;
  create, attach and replica sessions refuse until activate`

func enrollStore(ctx context.Context, c metav1.MetadataServiceClient, files pki.Files, args []string, stdout io.Writer) error {
	if files.Cert == "" || files.Key == "" || files.CA == "" {
		return errors.New("enroll-store requires mutual TLS client credentials")
	}
	if len(args) < 1 {
		return errors.New(enrollUsage)
	}
	flags, err := parseEnrollFlags(args[1:])
	if err != nil {
		return err
	}
	op, err := parseUUID16(flags["operation"])
	if err != nil {
		return fmt.Errorf("--operation: %w", err)
	}
	var out proto.Message
	switch args[0] {
	case "begin":
		evidence, err := parseSHA256(flags["evidence-sha256"])
		if err != nil {
			return fmt.Errorf("--evidence-sha256: %w", err)
		}
		binary, err := parseSHA256(flags["binary-inventory-sha256"])
		if err != nil {
			return fmt.Errorf("--binary-inventory-sha256: %w", err)
		}
		rev, err := parseU64(flags["expected-mode-revision"])
		if err != nil {
			return fmt.Errorf("--expected-mode-revision: %w", err)
		}
		profiles, err := parseProfiles(flags["active-profiles"])
		if err != nil {
			return err
		}
		out, err = c.BeginStoreEnrollment(ctx, &metav1.BeginStoreEnrollmentRequest{
			Operation: op, EvidenceDigest: evidence, BinaryInventoryDigest: binary,
			ActiveProfiles: profiles, ExpectedModeRevision: rev,
		})
		if err != nil {
			return err
		}
	case "inventory":
		rev, err := parseU64(flags["expected-revision"])
		if err != nil {
			return fmt.Errorf("--expected-revision: %w", err)
		}
		limit, err := parseLimit(flags["limit"])
		if err != nil {
			return err
		}
		cursor, err := parseCursor(flags["cursor"])
		if err != nil {
			return err
		}
		out, err = c.InventoryStores(ctx, &metav1.InventoryStoresRequest{
			Operation: op, ExpectedRevision: rev, Cursor: cursor, Limit: limit,
		})
		if err != nil {
			return err
		}
	case "bind":
		rev, err := parseU64(flags["expected-revision"])
		if err != nil {
			return fmt.Errorf("--expected-revision: %w", err)
		}
		gen, err := parseU64(flags["inventory-generation"])
		if err != nil {
			return fmt.Errorf("--inventory-generation: %w", err)
		}
		batch, err := parseUUID16(flags["batch"])
		if err != nil {
			return fmt.Errorf("--batch: %w", err)
		}
		bindings, err := readBindings(flags["file"])
		if err != nil {
			return err
		}
		out, err = c.EnrollStores(ctx, &metav1.EnrollStoresRequest{
			Operation: op, InventoryGeneration: gen, ExpectedRevision: rev, BatchId: batch, Bindings: bindings,
		})
		if err != nil {
			return err
		}
	case "item":
		key, err := parseCursor(flags["item-key"])
		if err != nil || len(key) == 0 {
			return errors.New("--item-key must be the returned opaque inventory key")
		}
		out, err = c.GetEnrollmentItem(ctx, &metav1.GetEnrollmentItemRequest{Operation: op, ItemKey: key})
		if err != nil {
			return err
		}
	case "correct":
		rev, err := parseU64(flags["expected-revision"])
		if err != nil {
			return fmt.Errorf("--expected-revision: %w", err)
		}
		gen, err := parseU64(flags["inventory-generation"])
		if err != nil {
			return fmt.Errorf("--inventory-generation: %w", err)
		}
		corr, err := parseUUID16(flags["correction"])
		if err != nil {
			return fmt.Errorf("--correction: %w", err)
		}
		curRev, err := parseU64(flags["expected-current-revision"])
		if err != nil {
			return fmt.Errorf("--expected-current-revision: %w", err)
		}
		curHash, err := parseSHA256(flags["expected-current-hash"])
		if err != nil {
			return fmt.Errorf("--expected-current-hash: %w", err)
		}
		convRev, err := parseU64(flags["expected-conversion-revision"])
		if err != nil {
			return fmt.Errorf("--expected-conversion-revision: %w", err)
		}
		item, binding, err := readCorrection(flags["file"])
		if err != nil {
			return err
		}
		out, err = c.CorrectStoreEnrollment(ctx, &metav1.CorrectStoreEnrollmentRequest{
			Operation: op, InventoryGeneration: gen, ExpectedRevision: rev, Correction: corr,
			Item: item, ExpectedCurrentRevision: curRev, ExpectedCurrentHash: curHash,
			ExpectedConversionRevision: convRev, Binding: binding,
		})
		if err != nil {
			return err
		}
	case "verify":
		rev, err := parseU64(flags["expected-revision"])
		if err != nil {
			return fmt.Errorf("--expected-revision: %w", err)
		}
		limit, err := parseLimit(flags["limit"])
		if err != nil {
			return err
		}
		cursor, err := parseCursor(flags["cursor"])
		if err != nil {
			return err
		}
		out, err = c.VerifyStoreEnrollment(ctx, &metav1.VerifyStoreEnrollmentRequest{
			Operation: op, ExpectedRevision: rev, Cursor: cursor, Limit: limit,
		})
		if err != nil {
			return err
		}
	case "activate":
		rev, err := parseU64(flags["expected-revision"])
		if err != nil {
			return fmt.Errorf("--expected-revision: %w", err)
		}
		gen, err := parseU64(flags["inventory-generation"])
		if err != nil {
			return fmt.Errorf("--inventory-generation: %w", err)
		}
		inv, err := parseSHA256(flags["inventory-sha256"])
		if err != nil {
			return fmt.Errorf("--inventory-sha256: %w", err)
		}
		ver, err := parseSHA256(flags["verify-sha256"])
		if err != nil {
			return fmt.Errorf("--verify-sha256: %w", err)
		}
		bin, err := parseSHA256(flags["binary-inventory-sha256"])
		if err != nil {
			return fmt.Errorf("--binary-inventory-sha256: %w", err)
		}
		out, err = c.ActivateStoreIdentity(ctx, &metav1.ActivateStoreIdentityRequest{
			Operation: op, InventoryGeneration: gen, ExpectedRevision: rev,
			InventoryDigest: inv, VerifyDigest: ver, BinaryInventoryDigest: bin,
		})
		if err != nil {
			return err
		}
	case "status":
		out, err = c.GetStoreEnrollment(ctx, &metav1.GetStoreEnrollmentRequest{Operation: op})
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown enroll-store command %q", args[0])
	}
	return writeJSON(stdout, out)
}

func parseEnrollFlags(args []string) (map[string]string, error) {
	out := map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") || i+1 >= len(args) {
			return nil, fmt.Errorf("enroll-store flags must be --name value pairs")
		}
		name := strings.TrimPrefix(a, "--")
		if name == "" || strings.ContainsAny(name, " \t\n") {
			return nil, fmt.Errorf("invalid enroll-store flag %q", a)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate --%s", name)
		}
		out[name] = args[i+1]
		i++
	}
	return out, nil
}

func parseUUID16(s string) ([]byte, error) {
	if len(s) != 36 || s != strings.ToLower(s) {
		return nil, errors.New("canonical lowercase UUID required")
	}
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != 16 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return nil, errors.New("canonical lowercase UUID required")
	}
	zero := true
	for _, v := range b {
		if v != 0 {
			zero = false
			break
		}
	}
	if zero {
		return nil, errors.New("UUID must be nonzero")
	}
	return b, nil
}

// parseSHA256 reads a digest in hex, or in the base64 that the JSON replies print.
func parseSHA256(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.Strict().DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	if len(s) != 64 || s != strings.ToLower(s) {
		return nil, errors.New("64 lowercase hex characters required")
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return nil, errors.New("64 lowercase hex characters required")
	}
	return b, nil
}

func parseU64(s string) (uint64, error) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, errors.New("canonical decimal integer required")
	}
	return strconv.ParseUint(s, 10, 64)
}

func parseLimit(s string) (uint32, error) {
	if s == "" {
		return 16, nil
	}
	n, err := parseU64(s)
	if err != nil || n < 1 || n > 16 {
		return 0, errors.New("--limit must be 1 to 16")
	}
	return uint32(n), nil
}

// parseCursor reads a key as the JSON replies print it.
func parseCursor(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) == 0 || len(b) > 512 {
		return nil, errors.New("the cursor must be a returned key, as printed")
	}
	return b, nil
}

func parseProfiles(s string) ([]uint32, error) {
	if s == "" {
		return []uint32{0}, nil
	}
	var out []uint32
	for _, p := range strings.Split(s, ",") {
		n, err := parseU64(p)
		if err != nil || n > 4 {
			return nil, errors.New("--active-profiles must be identity profile numbers 0 to 4")
		}
		out = append(out, uint32(n))
	}
	return out, nil
}

func readJSONFile(path string) ([]byte, error) {
	if path == "" || strings.ContainsAny(path, "\x00") {
		return nil, errors.New("--file is required")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 256<<10+1))
	if err != nil {
		return nil, err
	}
	if len(b) == 0 || len(b) > 256<<10 {
		return nil, errors.New("JSON input file must be 1 to 262144 bytes")
	}
	return b, nil
}

func readBindings(path string) ([]*metav1.EnrollmentBinding, error) {
	b, err := readJSONFile(path)
	if err != nil {
		return nil, err
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("bind file: %w", err)
	}
	if len(raw) == 0 || len(raw) > 16 {
		return nil, errors.New("bind file must contain 1 to 16 bindings")
	}
	out := make([]*metav1.EnrollmentBinding, 0, len(raw))
	for _, item := range raw {
		var binding metav1.EnrollmentBinding
		if err := protojson.Unmarshal(item, &binding); err != nil {
			return nil, fmt.Errorf("bind file: %w", err)
		}
		out = append(out, &binding)
	}
	return out, nil
}

func readCorrection(path string) (*metav1.InventoryItem, *metav1.EnrollmentBinding, error) {
	b, err := readJSONFile(path)
	if err != nil {
		return nil, nil, err
	}
	var wrap struct {
		Item    json.RawMessage `json:"item"`
		Binding json.RawMessage `json:"binding"`
	}
	if err := json.Unmarshal(b, &wrap); err != nil {
		return nil, nil, fmt.Errorf("correct file: %w", err)
	}
	var item metav1.InventoryItem
	var binding metav1.EnrollmentBinding
	if err := protojson.Unmarshal(wrap.Item, &item); err != nil {
		return nil, nil, fmt.Errorf("correct item: %w", err)
	}
	if err := protojson.Unmarshal(wrap.Binding, &binding); err != nil {
		return nil, nil, fmt.Errorf("correct binding: %w", err)
	}
	return &item, &binding, nil
}

func writeJSON(stdout io.Writer, out proto.Message) error {
	b, err := protojson.MarshalOptions{Multiline: true, EmitUnpopulated: false}.Marshal(out)
	if err != nil {
		return err
	}
	var pretty any
	if json.Unmarshal(b, &pretty) == nil {
		b, _ = json.MarshalIndent(pretty, "", "  ")
	}
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}
