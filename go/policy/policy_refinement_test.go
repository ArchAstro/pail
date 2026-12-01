package policy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	refinements "github.com/ArchAstro/quint-refinements/bindings/go"
)

// TestPolicyRefinesTheModel checks Parse, Decide and RequestOp against the Quint model of
// branch policy (verify/policy.qnt, scenarios in verify/policy_scenarios.qnt). load renders
// the model's document as JSON and parses it; decide and requestOp ask the real functions.
// After each, the parsed policy (or that parsing failed) and the answer must equal the
// model's. The Rust Policy runs the same scenarios (tests/policy_refinement.rs).
func TestPolicyRefinesTheModel(t *testing.T) {
	results, err := RefineAll(func(refinements.RuntimeValue) (*policyUnderTest, error) {
		return &policyUnderTest{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 20 {
		t.Fatalf("%d scenarios ran, want every one in verify/policy_scenarios.qnt (20)", len(results))
	}
	for _, r := range results {
		t.Logf("%s refined %d obligations", r.Scenario, r.EvaluatedObligations)
	}
}

type policyUnderTest struct {
	loaded bool
	policy *Policy // nil once loaded: the document was invalid
	answer refinements.RuntimeValue
}

// ---------- model values to real ones ----------

func modelVariant(v refinements.RuntimeValue) (string, refinements.RuntimeValue, error) {
	switch v := v.(type) {
	case refinements.Variant:
		return v.Tag, v.Value, nil
	case refinements.Text: // a unit constructor
		return string(v), v, nil
	}
	return "", nil, fmt.Errorf("expected a variant, got %s", v)
}

func modelText(v refinements.RuntimeValue) (string, error) {
	if t, ok := v.(refinements.Text); ok {
		return string(t), nil
	}
	return "", fmt.Errorf("expected text, got %s", v)
}

// modelChars reads a model Text: a string as its characters.
func modelChars(v refinements.RuntimeValue) (string, error) {
	l, ok := v.(refinements.List)
	if !ok {
		return "", fmt.Errorf("expected a list of characters, got %s", v)
	}
	var b strings.Builder
	for _, c := range l {
		s, err := modelText(c)
		if err != nil {
			return "", err
		}
		b.WriteString(s)
	}
	return b.String(), nil
}

func modelTexts(v refinements.RuntimeValue) ([]any, error) {
	l, ok := v.(refinements.List)
	if !ok {
		return nil, fmt.Errorf("expected a list, got %s", v)
	}
	out := []any{}
	for _, t := range l {
		s, err := modelText(t)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// fieldJSON is a field's JSON value (Field and RuleField share their shapes).
func fieldJSON(v refinements.RuntimeValue) (any, error) {
	tag, value, err := modelVariant(v)
	if err != nil {
		return nil, err
	}
	switch tag {
	case "FNull", "RNull":
		return nil, nil
	case "FInt", "RInt":
		i, ok := value.(refinements.Int)
		if !ok {
			return nil, fmt.Errorf("expected an integer, got %s", value)
		}
		return int64(i), nil
	case "FText", "RText":
		return modelText(value)
	case "FTexts", "RTexts":
		return modelTexts(value)
	case "FTextsThenNull", "RTextsThenNull":
		l, err := modelTexts(value)
		return append(l, nil), err
	case "FRules":
		m, ok := value.(refinements.Map)
		if !ok {
			return nil, fmt.Errorf("expected rules, got %s", value)
		}
		rules := map[string]any{}
		for _, e := range m.Entries() {
			glob, err := modelChars(e.Key)
			if err != nil {
				return nil, err
			}
			if rules[glob], err = ruleJSON(e.Value); err != nil {
				return nil, err
			}
		}
		return rules, nil
	}
	return nil, fmt.Errorf("unknown field %s", tag)
}

func ruleJSON(v refinements.RuntimeValue) (any, error) {
	tag, value, err := modelVariant(v)
	if err != nil {
		return nil, err
	}
	switch tag {
	case "RuleNull":
		return nil, nil
	case "RuleObject":
		return objectJSON(value)
	}
	return nil, fmt.Errorf("unknown rule %s", tag)
}

func objectJSON(v refinements.RuntimeValue) (map[string]any, error) {
	m, ok := v.(refinements.Map)
	if !ok {
		return nil, fmt.Errorf("expected an object, got %s", v)
	}
	out := map[string]any{}
	for _, e := range m.Entries() {
		name, err := modelText(e.Key)
		if err != nil {
			return nil, err
		}
		if out[name], err = fieldJSON(e.Value); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func modelCaller(v refinements.RuntimeValue) (Caller, error) {
	r, ok := v.(refinements.Record)
	if !ok {
		return Caller{}, fmt.Errorf("expected a caller, got %s", v)
	}
	principal, err := modelText(r["principal"])
	if err != nil {
		return Caller{}, err
	}
	groups, ok := r["groups"].(refinements.Set)
	if !ok {
		return Caller{}, fmt.Errorf("expected groups, got %s", r["groups"])
	}
	c := Caller{Principal: principal}
	for _, g := range groups.Members() {
		s, err := modelText(g)
		if err != nil {
			return Caller{}, err
		}
		c.Groups = append(c.Groups, s)
	}
	return c, nil
}

func modelOp(v refinements.RuntimeValue) (Op, error) {
	tag, _, err := modelVariant(v)
	if err != nil {
		return 0, err
	}
	switch tag {
	case "Read":
		return Read, nil
	case "Write":
		return Write, nil
	case "Delete":
		return Delete, nil
	}
	return 0, fmt.Errorf("unknown op %s", tag)
}

// ---------- real values to model ones ----------

func names(l []string) refinements.RuntimeValue {
	out := refinements.List{}
	for _, s := range l {
		out = append(out, refinements.Text(s))
	}
	return out
}

func chars(s string) refinements.RuntimeValue {
	out := refinements.List{}
	for _, c := range s {
		out = append(out, refinements.Text(string(c)))
	}
	return out
}

func opValue(op Op) refinements.RuntimeValue {
	return refinements.Text(map[Op]string{Read: "Read", Write: "Write", Delete: "Delete"}[op])
}

func policyValue(p *Policy) refinements.RuntimeValue {
	var branches []refinements.MapEntry
	for glob, r := range p.Branches {
		approvals := refinements.RuntimeValue(refinements.Text("NoApprovals"))
		if r.Approvals != nil {
			approvals = refinements.Variant{Tag: "NeedsApprovals", Value: refinements.Int(*r.Approvals)}
		}
		branches = append(branches, refinements.MapEntry{Key: chars(glob), Value: refinements.Record{
			"writers":        names(r.Writers),
			"approvals":      approvals,
			"requiredChecks": names(r.RequiredChecks),
		}})
	}
	return refinements.Record{
		"readers":  names(p.readers()),
		"admins":   names(p.Admins),
		"gc":       names(p.GC),
		"branches": refinements.NewMap(branches...),
	}
}

func (u *policyUnderTest) Snapshot() refinements.Evidence {
	policy := refinements.RuntimeValue(refinements.Text("NoPolicy"))
	switch {
	case u.loaded && u.policy == nil:
		policy = refinements.Text("Invalid")
	case u.loaded:
		policy = refinements.Variant{Tag: "Valid", Value: policyValue(u.policy)}
	}
	answer := u.answer
	if answer == nil {
		answer = refinements.Text("NoAnswer")
	}
	return refinements.StateEvidence{State: refinements.Record{"policy": policy, "answer": answer}}
}

func (u *policyUnderTest) Load(arguments []refinements.RuntimeValue) error {
	if len(arguments) != 1 {
		return fmt.Errorf("load takes a document, got %d arguments", len(arguments))
	}
	doc, err := objectJSON(arguments[0])
	if err != nil {
		return err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	u.loaded, u.answer = true, nil
	u.policy, _ = Parse(data)
	return nil
}

func (u *policyUnderTest) Decide(arguments []refinements.RuntimeValue) error {
	if len(arguments) != 3 {
		return fmt.Errorf("decide takes three arguments, got %d", len(arguments))
	}
	if u.policy == nil {
		return fmt.Errorf("decide without a valid policy")
	}
	c, err := modelCaller(arguments[0])
	if err != nil {
		return err
	}
	op, err := modelOp(arguments[1])
	if err != nil {
		return err
	}
	key, err := modelChars(arguments[2])
	if err != nil {
		return err
	}
	u.answer = refinements.Text("Denied")
	if u.policy.Decide(c, op, key).Allow {
		u.answer = refinements.Text("Allowed")
	}
	return nil
}

// RequestOp: the model's "" is a request without If-None-Match, as
// RequestOp takes it.
func (u *policyUnderTest) RequestOp(arguments []refinements.RuntimeValue) error {
	if len(arguments) != 3 {
		return fmt.Errorf("requestOp takes three arguments, got %d", len(arguments))
	}
	method, err := modelText(arguments[0])
	if err != nil {
		return err
	}
	key, err := modelChars(arguments[1])
	if err != nil {
		return err
	}
	inm, err := modelText(arguments[2])
	if err != nil {
		return err
	}
	u.answer = refinements.Variant{Tag: "Mapped", Value: opValue(RequestOp(method, key, inm))}
	return nil
}
