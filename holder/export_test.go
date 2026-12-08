package holder

import "time"

// BreakResume returns mc set up to fail right after an exec, before restoring, so tests can check the way back to
// the previous binary.
func BreakResume(mc MainConfig) MainConfig {
	mc.breakResume = true
	return mc
}

// SlowResume returns mc set up to wait for d right after an exec, before the holder handles signals itself.
func SlowResume(mc MainConfig, d time.Duration) MainConfig {
	mc.resumeDelay = d
	return mc
}
