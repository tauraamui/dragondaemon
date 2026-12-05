package tsv

import (
	"fmt"
	"strings"
)

// Kind is an event category. Its value is also its bit in the kind masks,
// so it must stay below 64.
type Kind uint16

const (
	KindUnknown Kind = 0
	KindMotion  Kind = 1
	KindPerson  Kind = 2
	KindVehicle Kind = 3
	KindAnimal  Kind = 4
	KindFace    Kind = 5
	KindManual  Kind = 6 // bookmarked by hand
)

var kindNames = map[Kind]string{
	KindUnknown: "unknown",
	KindMotion:  "motion",
	KindPerson:  "person",
	KindVehicle: "vehicle",
	KindAnimal:  "animal",
	KindFace:    "face",
	KindManual:  "manual",
}

var kindAliases = map[string]Kind{
	"pedestrian": KindPerson,
	"people":     KindPerson,
	"car":        KindVehicle,
	"pet":        KindAnimal,
	"dog":        KindAnimal,
	"cat":        KindAnimal,
}

func (k Kind) String() string {
	if n, ok := kindNames[k]; ok {
		return n
	}
	return fmt.Sprintf("kind(%d)", uint16(k))
}

// Bit returns the kind's bit in a kind mask.
func (k Kind) Bit() uint64 {
	if k >= 64 {
		return 0
	}
	return 1 << k
}

// ParseKind accepts a kind name or a common alias ("pedestrian", "car").
func ParseKind(s string) (Kind, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	for k, n := range kindNames {
		if n == s {
			return k, nil
		}
	}
	if k, ok := kindAliases[s]; ok {
		return k, nil
	}
	return 0, fmt.Errorf("unknown event kind %q", s)
}

// ParseKinds parses a comma-separated list into a mask. Empty means all.
func ParseKinds(s string) (uint64, error) {
	if strings.TrimSpace(s) == "" {
		return ^uint64(0), nil
	}
	var mask uint64
	for _, part := range strings.Split(s, ",") {
		k, err := ParseKind(part)
		if err != nil {
			return 0, err
		}
		mask |= k.Bit()
	}
	return mask, nil
}
