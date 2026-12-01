package store

// Every Go store backend checked against the Quint model of a store (verify/store_spec.qnt,
// scenarios in verify/store_scenarios.qnt), as tests/store_refinement.rs checks the Rust
// ones. Each model action is one Store method call; after each, the objects in the store
// and the method's reply must equal the model's: the same bodies, the same versions
// (numbered per key in the order the store issued them) and the same answer.
// PAIL_TEST_STORES adds real or emulated S3/GCS URLs; PAIL_GCS_EMULATOR names a
// pail-gcs-emulator binary to run for the gs:// backend.

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	refinements "github.com/ArchAstro/quint-refinements/bindings/go"
)

// prefix is where every scenario's keys live ("o/...").
const prefix = "o/"

func refine(t *testing.T, open func(t *testing.T) *Store) {
	t.Helper()
	results, err := RefineAll(func(refinements.RuntimeValue) (*storeUnderTest, error) {
		return &storeUnderTest{store: open(t), versions: map[string][]*Version{}, bodies: map[string]string{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		t.Logf("%s refined %d obligations", r.Scenario, r.EvaluatedObligations)
	}
	if len(results) != 6 {
		t.Fatalf("ran %d scenarios, want every one of verify/store_scenarios.qnt (6)", len(results))
	}
}

func TestMemoryStoreRefinesTheStoreModel(t *testing.T) {
	refine(t, func(*testing.T) *Store { return New(NewMemory(), "", "memory://") })
}

func TestFileStoreRefinesTheStoreModel(t *testing.T) {
	refine(t, func(t *testing.T) *Store {
		s, err := Open(context.Background(), "file://"+t.TempDir()+"/bucket", Options{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestGCSStoreRefinesTheStoreModel(t *testing.T) {
	base := gcsEmulator(t)
	refine(t, func(t *testing.T) *Store {
		s, err := Open(context.Background(), "gs://pail-test/"+runName(), Options{GCSBaseURL: base})
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestConfiguredStoresRefineTheStoreModel(t *testing.T) {
	urls := strings.Fields(os.Getenv("PAIL_TEST_STORES"))
	if len(urls) == 0 {
		skipOrFail(t, "PAIL_TEST_STORES is not set")
	}
	for _, u := range urls {
		t.Run(u, func(t *testing.T) {
			refine(t, func(t *testing.T) *Store {
				s, err := Open(context.Background(), u+"/"+runName(), Options{})
				if err != nil {
					t.Fatal(err)
				}
				return s
			})
		})
	}
}

// ---------- the refinement map: real store to model state ----------

// storeUnderTest is one scenario's store, and what the map needs to number its versions.
type storeUnderTest struct {
	store *Store
	// versions holds each key's versions, oldest first; nil is a delete, which the model
	// counts as a version (its tombstone) though the store issues none.
	versions map[string][]*Version
	// bodies is each key's last body, for its tombstone after a delete.
	bodies map[string]string
	reply  reply
	key    string
}

type reply struct {
	kind    string // NoReply, Done, Created, Swapped, Conflict, Found, Missing, Listed
	created bool
	body    string
	version Version
	keys    []string
}

var bg = context.Background()

func (s *storeUnderTest) number(key string, v Version, record bool) (int64, bool) {
	for i, seen := range s.versions[key] {
		if seen != nil && *seen == v {
			return int64(i + 1), true
		}
	}
	if !record {
		return 0, false
	}
	s.versions[key] = append(s.versions[key], &v)
	return int64(len(s.versions[key])), true
}

func versioned(body string, version int64, live bool) refinements.RuntimeValue {
	return refinements.Record{"body": refinements.Text(body), "version": refinements.Int(version), "live": refinements.Bool(live)}
}

// objects is every object under the prefix, read back, as the model's objects; a key seen
// before and now gone is a tombstone.
func (s *storeUnderTest) objects() (refinements.RuntimeValue, error) {
	listed, err := s.store.List(bg, prefix)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	var entries []refinements.MapEntry
	for _, o := range listed {
		data, v, ok, err := s.store.GetOpt(bg, o.Key)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%s listed but missing", o.Key)
		}
		n, _ := s.number(o.Key, v, true)
		s.bodies[o.Key] = string(data)
		live[o.Key] = true
		entries = append(entries, refinements.MapEntry{Key: refinements.Text(o.Key), Value: versioned(string(data), n, true)})
	}
	for key, body := range s.bodies {
		if !live[key] {
			entries = append(entries, refinements.MapEntry{Key: refinements.Text(key), Value: versioned(body, int64(len(s.versions[key])), false)})
		}
	}
	return refinements.NewMap(entries...), nil
}

func variant(tag string, v refinements.RuntimeValue) refinements.RuntimeValue {
	return refinements.Variant{Tag: tag, Value: v}
}

func (s *storeUnderTest) replyValue() (refinements.RuntimeValue, error) {
	number := func(v Version) (refinements.RuntimeValue, error) {
		n, ok := s.number(s.key, v, false)
		if !ok {
			return nil, fmt.Errorf("%s returned a version it never stored: %+v", s.key, v)
		}
		return refinements.Int(n), nil
	}
	r := s.reply
	switch r.kind {
	case "Created":
		return variant("Created", refinements.Bool(r.created)), nil
	case "Swapped":
		n, err := number(r.version)
		return variant("Swapped", n), err
	case "Found":
		n, err := number(r.version)
		return variant("Found", refinements.Record{"body": refinements.Text(r.body), "version": n}), err
	case "Listed":
		return variant("Listed", refinements.TextSet(r.keys...)), nil
	case "":
		return refinements.Text("NoReply"), nil
	default:
		return refinements.Text(r.kind), nil
	}
}

func (s *storeUnderTest) Snapshot() refinements.Evidence {
	objects, err := s.objects()
	if err != nil {
		panic(fmt.Sprintf("snapshot: %v", err))
	}
	rep, err := s.replyValue()
	if err != nil {
		panic(fmt.Sprintf("snapshot: %v", err))
	}
	return refinements.StateEvidence{State: refinements.Record{"objects": objects, "reply": rep}}
}

func text(args []refinements.RuntimeValue, i int) (string, error) {
	if i < len(args) {
		if v, ok := args[i].(refinements.Text); ok {
			return string(v), nil
		}
	}
	return "", fmt.Errorf("argument %d: expected text, got %v", i, args)
}

func integer(args []refinements.RuntimeValue, i int) (int64, error) {
	if i < len(args) {
		if v, ok := args[i].(refinements.Int); ok {
			return int64(v), nil
		}
	}
	return 0, fmt.Errorf("argument %d: expected an integer, got %v", i, args)
}

func (s *storeUnderTest) GetOpt(args []refinements.RuntimeValue) (err error) {
	if s.key, err = text(args, 0); err != nil {
		return err
	}
	data, v, ok, err := s.store.GetOpt(bg, s.key)
	if err != nil {
		return err
	}
	if !ok {
		s.reply = reply{kind: "Missing"}
		return nil
	}
	s.reply = reply{kind: "Found", body: string(data), version: v}
	return nil
}

func (s *storeUnderTest) PutNew(args []refinements.RuntimeValue) (err error) {
	if s.key, err = text(args, 0); err != nil {
		return err
	}
	data, err := text(args, 1)
	if err != nil {
		return err
	}
	created, err := s.store.PutNew(bg, s.key, []byte(data))
	s.reply = reply{kind: "Created", created: created}
	return err
}

func (s *storeUnderTest) PutAny(args []refinements.RuntimeValue) (err error) {
	if s.key, err = text(args, 0); err != nil {
		return err
	}
	data, err := text(args, 1)
	if err != nil {
		return err
	}
	s.reply = reply{kind: "Done"}
	return s.store.Put(bg, s.key, []byte(data))
}

func (s *storeUnderTest) swap(data string, expected *Version) error {
	v, ok, err := s.store.Cas(bg, s.key, []byte(data), expected)
	if err != nil {
		return err
	}
	if ok {
		s.reply = reply{kind: "Swapped", version: v}
	} else {
		s.reply = reply{kind: "Conflict"}
	}
	return nil
}

func (s *storeUnderTest) CasNew(args []refinements.RuntimeValue) (err error) {
	if s.key, err = text(args, 0); err != nil {
		return err
	}
	data, err := text(args, 1)
	if err != nil {
		return err
	}
	return s.swap(data, nil)
}

func (s *storeUnderTest) Cas(args []refinements.RuntimeValue) (err error) {
	if s.key, err = text(args, 0); err != nil {
		return err
	}
	version, err := integer(args, 1)
	if err != nil {
		return err
	}
	data, err := text(args, 2)
	if err != nil {
		return err
	}
	seen := s.versions[s.key]
	if version < 1 || int(version) > len(seen) || seen[version-1] == nil {
		return fmt.Errorf("the store never gave %s version %d", s.key, version)
	}
	return s.swap(data, seen[version-1])
}

func (s *storeUnderTest) Remove(args []refinements.RuntimeValue) (err error) {
	if s.key, err = text(args, 0); err != nil {
		return err
	}
	_, _, existed, err := s.store.GetOpt(bg, s.key)
	if err != nil {
		return err
	}
	if err := s.store.Delete(bg, s.key); err != nil {
		return err
	}
	if existed {
		s.versions[s.key] = append(s.versions[s.key], nil)
	}
	s.reply = reply{kind: "Done"}
	return nil
}

func (s *storeUnderTest) ListKeys([]refinements.RuntimeValue) error {
	listed, err := s.store.List(bg, prefix)
	if err != nil {
		return err
	}
	keys := make([]string, len(listed))
	for i, o := range listed {
		keys[i] = o.Key
	}
	sort.Strings(keys)
	s.reply = reply{kind: "Listed", keys: keys}
	return nil
}
