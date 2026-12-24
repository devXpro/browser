package contract

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// TabRuleValue is the rule a prefilled value of a FormState breaks: a key the form does not have, a field that is not
// FieldText, FieldDatetime, FieldTextarea, FieldEmoji, FieldChoice or FieldPeople, too long, or a value
// ValidFormValue refuses. The other rules of a FormState are
// TabRuleSize, TabRuleJSON and TabRuleLength.
const TabRuleValue = "value"

// TabRuleOption is the rule an option of a FormState breaks: options for a field that is no choice or people field,
// too many, an id that breaks the id pattern or repeats, a label that is empty or too long, or a choice field left
// with no option at all.
const TabRuleOption = "option"

// ParseFormState parses and checks the answer of GET /hub/v1/forms/{form} for form, the manifest's declaration. Like
// ParseTabDocument it ignores unknown fields, cleans every text (CleanTabText) and returns a *TabError that names
// the rule and never the content. A Key of a form without a field sealed to the module is dropped (fields sealed to
// the device need none); the hub still checks a Key it keeps with sealed.CheckKey.
func ParseFormState(raw []byte, form Form) (FormState, error) {
	if len(raw) > FormMaxStateBytes {
		return FormState{}, &TabError{Rule: TabRuleSize,
			Msg: fmt.Sprintf("must be at most %d bytes, got %d", FormMaxStateBytes, len(raw))}
	}
	var st FormState
	if err := decodeTab(raw, &st); err != nil {
		return FormState{}, err
	}
	var err error
	if st.Notice, err = tabText(st.Notice, "notice", FormMaxNotice, false); err != nil {
		return FormState{}, err
	}
	fields := make(map[string]SetupField, len(form.Fields))
	for _, f := range form.Fields {
		fields[f.Key] = f
	}
	if st.Options, err = checkFormOptions(st.Options, fields); err != nil {
		return FormState{}, err
	}
	for _, k := range slices.Sorted(maps.Keys(st.Values)) {
		v := st.Values[k]
		f, ok := fields[k]
		if !ok {
			return FormState{}, &TabError{Rule: TabRuleValue, Path: "values", Msg: "a key the form does not have"}
		}
		limit := FormMaxValueBytes
		switch f.Type {
		case FieldText, FieldDatetime, FieldEmoji, FieldChoice, FieldPeople:
		case FieldTextarea:
			limit = FormMaxTextareaBytes
		default:
			return FormState{}, &TabError{Rule: TabRuleValue, Path: "values." + k,
				Msg: "only a text, datetime, textarea, emoji, choice or people field is prefilled"}
		}
		if len(v) > limit {
			return FormState{}, &TabError{Rule: TabRuleValue, Path: "values." + k, Msg: fmt.Sprintf("at most %d bytes", limit)}
		}
		offered := []string(nil)
		if f.Type == FieldChoice || f.Type == FieldPeople {
			offered = offeredIDs(f, st.Options[k])
		}
		if !ValidFormValue(f, v, offered) {
			return FormState{}, &TabError{Rule: TabRuleValue, Path: "values." + k,
				Msg: "not a value this field takes (for a choice or people field: ids of the options offered)"}
		}
		st.Values[k] = CleanTabText(v)
	}
	for _, f := range form.Fields {
		if f.Type == FieldChoice && len(offeredIDs(f, st.Options[f.Key])) == 0 {
			return FormState{}, &TabError{Rule: TabRuleOption, Path: "options." + f.Key,
				Msg: "a choice field has no options: declare them in the manifest or send them with the state"}
		}
	}
	if !slices.ContainsFunc(form.Fields, func(f SetupField) bool { return f.Type == FieldSealed && f.Seal != SealDevice }) {
		st.Key = nil
	}
	return st, nil
}

// ParseFormRefusal reads a module's 4xx answer (not 401) to GET or POST /hub/v1/forms/{form} for form. It reports
// false when the body is no FormRefusal with a message, which the hub then treats as a module that broke the
// contract. The message is cleaned (CleanTabText) and cut to FormMaxMessage characters; an Error that is no code
// becomes "", and a Field that names no field of form is dropped.
func ParseFormRefusal(raw []byte, form Form) (FormRefusal, bool) {
	var r FormRefusal
	if json.Unmarshal(raw, &r) != nil {
		return FormRefusal{}, false
	}
	r.Message = CleanTabText(r.Message)
	if strings.TrimSpace(r.Message) == "" {
		return FormRefusal{}, false
	}
	if utf8.RuneCountInString(r.Message) > FormMaxMessage {
		r.Message = string([]rune(r.Message)[:FormMaxMessage-1]) + "…"
	}
	if !reCode.MatchString(r.Error) {
		r.Error = ""
	}
	if !slices.ContainsFunc(form.Fields, func(f SetupField) bool { return f.Key == r.Field }) {
		r.Field = ""
	}
	return r, true
}

// offeredIDs are the ids a choice or people field offers now: the module's per-opening options when it sent any for the
// field, else the manifest's. Never nil.
func offeredIDs(f SetupField, opts []FormOption) []string {
	if len(opts) > 0 {
		ids := make([]string, len(opts))
		for i, o := range opts {
			ids[i] = o.ID
		}
		return ids
	}
	if ids := StaticOptionIDs(f); ids != nil {
		return ids
	}
	return []string{}
}

// checkFormOptions checks and cleans the per-opening options of a FormState: only for choice and people fields of the
// form, at most FormMaxOptions each, ids of the tab's pattern and unique, a label of 1..FormMaxLabel characters, an
// emoji by the rule of a row's, an initial as a person's.
func checkFormOptions(all map[string][]FormOption, fields map[string]SetupField) (map[string][]FormOption, error) {
	for _, k := range slices.Sorted(maps.Keys(all)) {
		path := "options." + k
		if f, ok := fields[k]; !ok || f.Type != FieldChoice && f.Type != FieldPeople {
			return nil, &TabError{Rule: TabRuleOption, Path: path, Msg: "not a choice or people field of the form"}
		}
		list := all[k]
		if len(list) > FormMaxOptions {
			return nil, &TabError{Rule: TabRuleOption, Path: path, Msg: fmt.Sprintf("at most %d options, got %d", FormMaxOptions, len(list))}
		}
		ids := make(map[string]bool, len(list))
		for i := range list {
			o, opath := &list[i], fmt.Sprintf("%s[%d]", path, i)
			if !reTabID.MatchString(o.ID) || ids[o.ID] {
				return nil, &TabError{Rule: TabRuleOption, Path: opath + ".id", Msg: "must match " + reTabID.String() + " and be unique"}
			}
			ids[o.ID] = true
			var err error
			if o.Label, err = tabText(o.Label, opath+".label", FormMaxLabel, true); err != nil {
				return nil, err
			}
			if err := tabEmoji(o.Emoji, opath+".emoji"); err != nil {
				return nil, err
			}
			if o.Initial, err = tabInitial(o.Initial, opath+".initial"); err != nil {
				return nil, err
			}
			o.Color = nil // the hub's, never the module's
		}
	}
	return all, nil
}
