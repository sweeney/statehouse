package state

import (
	"sync"
	"time"

	"github.com/sweeney/statehouse/internal/device"
	"github.com/sweeney/statehouse/internal/model"
)

// Store holds the in-memory state of all known devices plus the
// current whole-house state. Access is serialised through an RWMutex.
//
// Devices are indexed by two scheme-aware keys:
//
//   - byPrimary maps "scheme:primary" (e.g. "zigbee:0x00158d...") to
//     the engine-facing device id. This is the stable canonical index.
//   - byDisplay maps "scheme:display" (e.g. "zigbee:kitchen_kettle")
//     to the device id. It exists for the case where a device's
//     payload arrives before its protocol-stable id is known — the
//     adapter falls back to Primary=Display, and the engine merges
//     the records when the real Primary is later learned.
type Store struct {
	mu        sync.RWMutex
	dev       map[string]*deviceEntry
	byPrimary map[string]string
	byDisplay map[string]string
	house     model.House
	signals   *SignalStore
	actLog    *activityLog
}

type deviceEntry struct {
	Device  model.Device
	Runtime *device.Runtime

	// availabilityOfflineAt is non-nil once the adapter signalled
	// offline; it stays in offline_pending until the debounce elapses.
	availabilityOfflineAt *time.Time

	// reportedOffline is set by Engine.ReportOffline and cleared when the
	// device comes back online. While it is set the silence rule leaves the
	// device alone: the adapter's offline says more than silence does.
	reportedOffline bool

	// restored marks a Latest seeded from before a restart (#111): a
	// placeholder that the first real reading replaces whole.
	restored bool

	// explicitAvailability is set once an adapter has reported availability
	// for this device through SetAvailability. Such a device is exempt from
	// the silence rule: its own signal is trusted over silence (#93).
	explicitAvailability bool

	// silent is set while the silence rule holds the device at availability
	// and activity "unknown". The runtime keeps running underneath; a fresh
	// reading or an explicit availability report clears it and the public
	// activity is restored from the runtime.
	silent bool

	// unannouncedCycle is set when a cycle started while silent, so its
	// cycle_started was held back; its cycle_finished is held back too,
	// keeping starts and finishes paired for listeners.
	unannouncedCycle bool
}

// NewStore returns an empty store with whole-house state = unknown.
func NewStore() *Store {
	return &Store{
		dev:       make(map[string]*deviceEntry),
		byPrimary: make(map[string]string),
		byDisplay: make(map[string]string),
		signals:   newSignalStore(),
		actLog:    newActivityLog(),
		house: model.House{
			Occupancy: model.OccupancyDimension{State: model.OccupancyUnknown},
			Activity:  model.HouseActivityDimension{State: model.HouseActivityUnknown},
			Mode:      model.ModeDimension{State: model.ModeUnknown},
		},
	}
}

// Upsert installs a device record at id with the given runtime. It is
// idempotent: subsequent calls update identity/profile metadata
// without resetting runtime state. Empty identity fields don't
// overwrite previously-known non-empty ones — a device payload that
// arrives without the canonical Primary keeps the IEEE we already
// learned from bridge/devices.
func (s *Store) Upsert(id string, d model.Device, rt *device.Runtime) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.dev[id]
	var prevScheme, prevPrimary, prevDisplay string
	if !ok {
		entry = &deviceEntry{Device: d, Runtime: rt}
		s.dev[id] = entry
	} else {
		prevScheme = entry.Device.Identity.Scheme
		prevPrimary = entry.Device.Identity.Primary
		prevDisplay = entry.Device.Identity.Display
		if d.DisplayName != "" {
			entry.Device.DisplayName = d.DisplayName
		}
		if d.Class != "" {
			entry.Device.Class = d.Class
		}
		if d.Room != "" {
			entry.Device.Room = d.Room
		}
		if d.Floor != "" {
			entry.Device.Floor = d.Floor
		}
		if d.Covers != "" {
			entry.Device.Covers = d.Covers
		}
		// part_of follows the placement rule: an absent value means "not
		// republished", so it keeps the last known one rather than clearing it.
		if d.PartOf != "" {
			entry.Device.PartOf = d.PartOf
		}
		if d.Location != "" {
			entry.Device.Location = d.Location
		}
		if d.Identity.Scheme != "" {
			entry.Device.Identity.Scheme = d.Identity.Scheme
		}
		if d.Identity.Primary != "" {
			entry.Device.Identity.Primary = d.Identity.Primary
		}
		if d.Identity.Display != "" {
			entry.Device.Identity.Display = d.Identity.Display
		}
		entry.Device.Unclassified = d.Unclassified
	}
	// Refresh indexes from the merged identity, not from the raw input
	// — that way a partial Upsert doesn't drop indexes set earlier.
	merged := entry.Device.Identity
	// Evict orphan index entries when the scheme or key changes (e.g.
	// phantom Primary=Display gets upgraded to a real IEEE). Without
	// this, byPrimary/byDisplay retain forever-pointing entries to the
	// live id for every identity transition — both a slow memory leak
	// and a correctness hazard for LookupID against stale keys.
	if prevScheme != "" && prevPrimary != "" &&
		(prevScheme != merged.Scheme || prevPrimary != merged.Primary) {
		delete(s.byPrimary, prevScheme+":"+prevPrimary)
	}
	if prevScheme != "" && prevDisplay != "" &&
		(prevScheme != merged.Scheme || prevDisplay != merged.Display) {
		delete(s.byDisplay, prevScheme+":"+prevDisplay)
	}
	if merged.Scheme != "" && merged.Primary != "" {
		s.byPrimary[merged.Scheme+":"+merged.Primary] = id
	}
	if merged.Scheme != "" && merged.Display != "" {
		displayKey := merged.Scheme + ":" + merged.Display
		// If byDisplay is being reassigned to a different device, the
		// previous holder may be an orphaned phantom (Primary == Display).
		// Phantoms are safe to tombstone: they were created as a fallback
		// before the IEEE was known, and the real device has now claimed
		// their display name. A real device (Primary != Display) is NOT
		// tombstoned — it remains reachable via its stable byPrimary key.
		if oldID, collision := s.byDisplay[displayKey]; collision && oldID != id {
			if orphan, exists := s.dev[oldID]; exists {
				oid := orphan.Device.Identity
				if oid.Primary != "" && oid.Primary == oid.Display {
					delete(s.byPrimary, oid.Scheme+":"+oid.Primary)
					delete(s.dev, oldID)
				}
			}
		}
		s.byDisplay[displayKey] = id
	}
}

// LookupID resolves an identity to a stored device id. It checks the
// canonical "scheme:primary" index first, then "scheme:display" as a
// fallback. Returns "" if no record matches.
func (s *Store) LookupID(identity model.DeviceIdentity) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if identity.Scheme != "" && identity.Primary != "" {
		if id, ok := s.byPrimary[identity.Scheme+":"+identity.Primary]; ok {
			return id
		}
	}
	if identity.Scheme != "" && identity.Display != "" {
		if id, ok := s.byDisplay[identity.Scheme+":"+identity.Display]; ok {
			return id
		}
	}
	return ""
}

// Rename updates the display-name index for a device. No-op if the
// device is not known. Adapters call this when an upstream protocol
// renames a device (e.g. a Z2M friendly_name change).
func (s *Store) Rename(id, oldDisplay, newDisplay string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.dev[id]
	if !ok {
		return
	}
	scheme := entry.Device.Identity.Scheme
	if oldDisplay != "" && scheme != "" {
		delete(s.byDisplay, scheme+":"+oldDisplay)
	}
	if newDisplay != "" && scheme != "" {
		s.byDisplay[scheme+":"+newDisplay] = id
		entry.Device.Identity.Display = newDisplay
	}
}

// Get returns a snapshot of the device record.
func (s *Store) Get(id string) (model.Device, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.dev[id]
	if !ok {
		return model.Device{}, false
	}
	return entry.Device, true
}

// Devices returns a snapshot map of all devices.
func (s *Store) Devices() map[string]model.Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]model.Device, len(s.dev))
	for id, e := range s.dev {
		out[id] = e.Device
	}
	return out
}

// House returns the current whole-house state.
func (s *Store) House() model.House {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.house
}

// Snapshot returns the full point-in-time state.
func (s *Store) Snapshot() model.Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := model.Snapshot{
		GeneratedAt: time.Now().UTC(),
		House:       s.house,
		Devices:     make(map[string]model.Device, len(s.dev)),
	}
	for id, e := range s.dev {
		out.Devices[id] = e.Device
	}
	return out
}

// ActiveSignals returns all non-expired ActivitySignals as of now.
func (s *Store) ActiveSignals(now time.Time) []model.ActivitySignal {
	return s.signals.Active(now)
}

// LastSignalAt returns the high-water mark of signal activity: the
// most recent time a signal was asserted, explicitly cleared, or
// expired via TTL. Zero if no signal has ever been seen.
func (s *Store) LastSignalAt() time.Time {
	return s.signals.LastAt()
}

// AppendActivity adds a record to the recent-activity ring buffer.
func (s *Store) AppendActivity(r model.ActivityRecord) {
	s.actLog.Append(r)
}

// UpdateActivity finds the most recent record with the given ID and calls fn.
func (s *Store) UpdateActivity(id string, fn func(*model.ActivityRecord)) {
	s.actLog.Update(id, fn)
}

// UpsertActivity updates the most recent record with r.ID by fn, or appends
// r if the log no longer has one. See activityLog.Upsert.
func (s *Store) UpsertActivity(r model.ActivityRecord, fn func(*model.ActivityRecord)) {
	s.actLog.Upsert(r, fn)
}

// RecentActivity returns up to limit recent activity records, newest first.
func (s *Store) RecentActivity(limit int) []model.ActivityRecord {
	return s.actLog.Recent(limit)
}

// ProfiledDevice pairs a device's resolved runtime profile with its stored device
// record.
//
// The two carry placement (room, floor, covers, part_of) under opposite update rules, and the
// pairing exists so a caller cannot pick the wrong one by accident. Device is
// AUTHORITATIVE for placement: it is merged so an absent field does not overwrite,
// while Runtime.Profile is replaced wholesale on every EnsureDiscovered — including
// the one ReloadConfig runs for every known device on SIGHUP. A republished namespace
// record that drops a placement key therefore clears it from the profile but not from
// the device, and anything serving placement out of the profile would answer
// differently from /state one SIGHUP later.
//
// Profile remains authoritative for what it alone knows: class, energy strategy,
// thresholds and how the device was resolved.
type ProfiledDevice struct {
	Profile device.Profile
	Device  model.Device
}

// ProfiledDevices returns both records for every device that has a runtime, taken
// under a single read lock so a concurrent reload cannot tear a pair apart.
func (s *Store) ProfiledDevices() map[string]ProfiledDevice {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]ProfiledDevice, len(s.dev))
	for id, e := range s.dev {
		if e.Runtime != nil {
			out[id] = ProfiledDevice{Profile: e.Runtime.Profile, Device: e.Device}
		}
	}
	return out
}

// GetProfiled returns both records for one device. Reports false when the device is
// unknown or has no runtime yet, matching ProfiledDevices' membership exactly.
func (s *Store) GetProfiled(id string) (ProfiledDevice, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.dev[id]
	if !ok || e.Runtime == nil {
		return ProfiledDevice{}, false
	}
	return ProfiledDevice{Profile: e.Runtime.Profile, Device: e.Device}, true
}

// withEntry is a helper that runs fn while holding the write lock.
func (s *Store) withEntry(id string, fn func(*deviceEntry)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.dev[id]
	if !ok {
		return false
	}
	fn(entry)
	return true
}

// setHouseElectricity atomically replaces the electricity summary on
// the house state. Unlike setHouse this does not run change detection
// — the floats wiggle on every meter reading, so attempting to
// dedupe would either spam EvtHouseStateChanged or require a
// sensitivity threshold that doesn't belong in the store.
func (s *Store) setHouseElectricity(e model.ElectricitySummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.house.Electricity = e
}

// setHouse atomically replaces the whole-house state. Returns true if
// any dimension's state changed.
func (s *Store) setHouse(h model.House) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	changed := false
	if s.house.Occupancy.State != h.Occupancy.State {
		h.Occupancy.LastChanged = now
		changed = true
	} else {
		h.Occupancy.LastChanged = s.house.Occupancy.LastChanged
	}
	if s.house.Activity.State != h.Activity.State {
		h.Activity.LastChanged = now
		changed = true
	} else {
		h.Activity.LastChanged = s.house.Activity.LastChanged
	}
	if s.house.Mode.State != h.Mode.State {
		h.Mode.LastChanged = now
		changed = true
	} else {
		h.Mode.LastChanged = s.house.Mode.LastChanged
	}
	h.Electricity = s.house.Electricity
	s.house = h
	return changed
}
