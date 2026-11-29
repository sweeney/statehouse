package device

// StalenessSecondsForClass returns the staleness threshold in seconds for class.
// override, when non-nil, takes precedence over the class default.
func StalenessSecondsForClass(class string, override *int) float64 {
	if override != nil {
		return float64(*override)
	}
	switch class {
	case ClassShortBurst, ClassCyclePower, ClassContinuous, ClassMedia:
		return 900
	case ClassBinaryState, ClassScheduledBinary:
		return 3600
	case ClassHotWaterSystem, ClassHotWaterCylinder:
		// washhouse refreshes about every 30 s but can hold State for
		// thermal.stale_after (2 min); a cylinder is judged on sweep_at.
		return 180
	default:
		return 3600
	}
}
