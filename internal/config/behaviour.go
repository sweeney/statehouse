package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// This file holds the rules for applying a statehouse_behaviour document
// (see docs/remote-config.md, "How each namespace is applied"):
//
//   - The four sections (energy, availability, house, adapters) are built from
//     Default() plus the document, and nothing else. What the caller's config
//     held does not matter, so a key or section the document leaves out is the
//     default, and applying the same document twice gives the same result.
//     Before #86 each section was decoded into a zero struct instead, so a key
//     left out became zero: production lost sleeping_after that way.
//   - A key that is present replaces the default, including an explicit zero
//     duration. JSON null, for a section or a key, is the same as leaving it
//     out.
//   - Anything statehouse cannot use refuses the whole document, and none of
//     it is applied: an unknown or misspelt key, a wrong type, an empty or
//     unparseable duration, an out-of-range value, or a timezone that does not
//     resolve.
//
// Keeping this pure (no I/O, logging or status recording) lets the rules be
// unit-tested without a config service; Fetcher.applyBehaviour only
// fetches, records the outcome and commits.

// behaviourWire is the statehouse_behaviour document with each section kept
// raw. Each present section is then decoded explicitly onto its default (see
// overlayBehaviour), rather than by pre-seeding pointers for encoding/json to
// decode into.
type behaviourWire struct {
	Energy       json.RawMessage `json:"energy"`
	Availability json.RawMessage `json:"availability"`
	House        json.RawMessage `json:"house"`
	Adapters     json.RawMessage `json:"adapters"`
}

// overlayBehaviour returns base with its four behaviour sections replaced by
// Default()'s, with doc's keys applied over them. Every other field of base is
// returned as it was. On any error it returns base unchanged and an error
// naming the section and key at fault.
func overlayBehaviour(base Config, doc []byte) (Config, error) {
	if err := checkDuplicateKeys(doc); err != nil {
		return base, err
	}
	var w behaviourWire
	if err := strictUnmarshal(doc, &w); err != nil {
		return base, err
	}

	// Seeded from Default(), not from base: "absent means default" then holds
	// by construction, whatever the caller passes. Default()'s adapters have
	// no Enabled pointers, so there is nothing for decoding to write through.
	def := Default()
	energy, availability, house, adapters := def.Energy, def.Availability, def.House, def.Adapters

	// Closures rather than method values: a method value on a value receiver
	// (energy.validate) would bind a copy of energy taken here, before decode
	// has run, and validate the default instead of the result.
	sections := []struct {
		name     string
		raw      json.RawMessage
		decode   func([]byte) error
		validate func() error
	}{
		{"energy", w.Energy, energy.UnmarshalJSON, func() error { return energy.validate() }},
		{"availability", w.Availability, availability.UnmarshalJSON, func() error { return availability.validate() }},
		{"house", w.House, house.UnmarshalJSON, func() error { return house.validate() }},
		{"adapters", w.Adapters, func(b []byte) error {
			// Adapters replace the section whole: decode onto a zero struct,
			// which is the default (zigbee2mqtt on, the rest off) apart from
			// base_topic, which fillDefaults supplies.
			var a AdaptersConfig
			if err := strictUnmarshal(b, &a); err != nil {
				return err
			}
			a.fillDefaults()
			adapters = a
			return nil
		}, func() error { return adapters.validate() }},
	}
	for _, s := range sections {
		if isPresent(s.raw) {
			if err := s.decode(s.raw); err != nil {
				return base, fmt.Errorf("%s: %w", s.name, err)
			}
		}
		// Validate present and absent sections alike: an absent one is the
		// default, which TestDefaultBehaviourValidates keeps valid, so this
		// costs nothing and needs no special case.
		if s.validate != nil {
			if err := s.validate(); err != nil {
				return base, fmt.Errorf("%s: %w", s.name, err)
			}
		}
	}

	out := base
	out.Energy, out.Availability, out.House, out.Adapters = energy, availability, house, adapters
	return out, nil
}

// isPresent reports whether a raw section was given a value: a section that
// was left out, or given as null, is applied as its default. encoding/json
// hands a json.RawMessage field the exact bytes of the value, so "null" needs
// no trimming.
func isPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// strictUnmarshal decodes b into into like json.Unmarshal, but refuses a key
// that into does not have, so a misspelt key (sleeping_afer) is an error
// rather than silently meaning "default". encoding/json matches keys
// case-insensitively; overlayBehaviour refuses a key given twice (in any case)
// before this runs, so that does not matter.
func strictUnmarshal(b []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON value")
	}
	return nil
}

// validate reports the first energy value statehouse cannot use. A divergence
// threshold of 0 or less would make every counter-strategy cycle warn
// (engine.go compares pct >= threshold). A max_integration_gap of 0 is valid:
// the integrator then never clamps.
func (e EnergyConfig) validate() error {
	if !(e.DivergenceWarningPct > 0) {
		return fmt.Errorf("divergence_warning_pct must be greater than 0, got %v", e.DivergenceWarningPct)
	}
	return nonNegative("max_integration_gap", e.MaxIntegrationGap)
}

// validate reports a negative offline_debounce or silence_multiplier. 0 is
// valid for both: no debounce, and no silence rule.
func (a AvailabilityConfig) validate() error {
	if err := nonNegative("offline_debounce", a.OfflineDebounce); err != nil {
		return err
	}
	if a.SilenceMultiplier < 0 {
		return fmt.Errorf("silence_multiplier must not be negative, got %v", a.SilenceMultiplier)
	}
	return nil
}

// validate reports the first house value statehouse cannot use. A negative
// duration is refused because house.go reads them inconsistently (it gates on
// > 0 in some places and == 0 in others), so it would be neither "off" nor
// "on". 0 is valid and turns that rule off. The timezone must resolve:
// Location() would otherwise fall back to UTC silently and put the night/day
// window an hour out for half the year. "" (UTC) and "Local" (the host's
// zone) are both documented and resolve.
func (h HouseConfig) validate() error {
	for _, d := range []struct {
		name string
		v    time.Duration
	}{
		{"quiet_after", h.QuietAfter},
		{"empty_after", h.EmptyAfter},
		{"sleeping_after", h.SleepingAfter},
	} {
		if err := nonNegative(d.name, d.v); err != nil {
			return err
		}
	}
	if h.Timezone != "" {
		if _, err := time.LoadLocation(h.Timezone); err != nil {
			return fmt.Errorf("timezone %q: %w", h.Timezone, err)
		}
	}
	return nil
}

func nonNegative(name string, d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("%s must not be negative, got %v", name, d)
	}
	return nil
}

// checkDuplicateKeys refuses an object, at any depth, that names a key twice,
// comparing keys case-insensitively as encoding/json matches them. Otherwise
// {"house":{"sleeping_after":"0s"},"House":null} would apply cleanly with the
// second key resetting house to its defaults, and two copies of an adapter
// would merge. Input that is not valid JSON is left to json.Unmarshal.
func checkDuplicateKeys(doc []byte) error {
	err := walkKeys(json.NewDecoder(bytes.NewReader(doc)))
	if errors.Is(err, errBadJSON) {
		return nil
	}
	return err
}

// errBadJSON stops the whole walk on a syntax error: after a failed Token,
// dec.More can keep returning true, so carrying on could loop forever.
var errBadJSON = errors.New("not valid JSON")

// walkKeys reads one JSON value from dec, checking every object in it.
func walkKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return errBadJSON
	}
	if tok != json.Delim('{') && tok != json.Delim('[') {
		return nil
	}
	seen := map[string]bool{}
	for dec.More() {
		if tok == json.Delim('{') {
			key, err := dec.Token()
			if err != nil {
				return errBadJSON
			}
			k := strings.ToLower(key.(string))
			if seen[k] {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[k] = true
		}
		if err := walkKeys(dec); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return errBadJSON
	}
	return nil
}
