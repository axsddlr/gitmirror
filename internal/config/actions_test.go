package config

import "testing"

// Actions are off in a copy by default; disable_actions: false is the opt-in
// for keeping them, and defaults can opt in for every rule.
func TestDisableActions(t *testing.T) {
	c := mustParse(t, doc("", okRule), nil, nil)
	if !c.Rules[0].Effective(c.Defaults).DisableActions {
		t.Fatal("Actions are not off by default")
	}
	c = mustParse(t, doc("", okRule+"    disable_actions: false\n"), nil, nil)
	if c.Rules[0].Effective(c.Defaults).DisableActions {
		t.Fatal("disable_actions: false did not opt in")
	}
	c = mustParse(t, doc("defaults: {disable_actions: false}\n", okRule), nil, nil)
	if c.Rules[0].Effective(c.Defaults).DisableActions {
		t.Fatal("the defaults opt-in was ignored")
	}
	// An explicit rule value wins over the defaults.
	c = mustParse(t, doc("defaults: {disable_actions: false}\n", okRule+"    disable_actions: true\n"), nil, nil)
	if !c.Rules[0].Effective(c.Defaults).DisableActions {
		t.Fatal("the rule did not override the defaults")
	}
}
