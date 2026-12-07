package model

import (
	"strconv"
	"strings"
)

// Level is the generation of what a model captures. Every pg-dac version
// reads at least what the previous one did, and sometimes more: a model read
// by a newer version can hold an attribute an older one never looked at.
// Comparing a model recorded at an older level (a drift baseline) with one
// read at the current level would report each such addition as a change, so
// a comparison across levels first removes from the newer model what the
// older level does not capture (AtLevel).
//
//	0  up to 0.9.6
//	1  0.9.7: default privileges (ALTER DEFAULT PRIVILEGES)
//
// Attributes no comparison looks at without being asked (object owners, read
// since 0.9.8, are compared only with a project owner set) need no level.
const Level = 1

// LevelOfGenerator returns the level of a model recorded by generator ("pg-dac
// 0.9.3"), for records that predate storing the level. A generator it cannot
// read counts as level 0: comparing too little of an old record is safe,
// comparing what it never held is not.
func LevelOfGenerator(generator string) int {
	v := strings.TrimPrefix(strings.TrimSpace(generator), "pg-dac ")
	v = strings.TrimPrefix(v, "v")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 3 {
		return 0
	}
	digits := strings.FieldsFunc(parts[2], func(r rune) bool { return r < '0' || r > '9' })
	if len(digits) == 0 || !strings.HasPrefix(parts[2], digits[0]) {
		return 0
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	patch, err3 := strconv.Atoi(digits[0])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0
	}
	switch {
	case major > 0 || minor > 9 || (minor == 9 && patch >= 7):
		return 1
	default:
		return 0
	}
}

// AtLevel returns a copy of d without what models of the given level do not
// capture; d itself is left as it is. At the current level (or above) it
// returns d.
func (d *Database) AtLevel(level int) *Database {
	if d == nil || level >= Level {
		return d
	}
	data, err := d.Marshal()
	if err != nil {
		return d
	}
	c, err := Unmarshal(data)
	if err != nil {
		return d
	}
	if level < 1 {
		c.DefaultPrivileges = nil
	}
	return c
}
