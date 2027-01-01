package canvas

import (
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxLabels = 20

// ErrInvalidLabel is returned for an invalid name or too many labels.
var ErrInvalidLabel = errors.New("invalid canvas label")

// NormalizeLabel trims a plain-text label and checks its length and contents.
func NormalizeLabel(name string) (string, error) {
	if !utf8.ValidString(name) || strings.ContainsFunc(name, hiddenLabelRune) {
		return "", ErrInvalidLabel
	}
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > 48 || !strings.ContainsFunc(name, visibleLabelRune) {
		return "", ErrInvalidLabel
	}
	return name, nil
}

// Joiners are needed in some scripts and emoji, but do not count as visible.
func hiddenLabelRune(r rune) bool {
	return r != '\u200c' && r != '\u200d' && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
}

func visibleLabelRune(r rune) bool {
	return unicode.IsGraphic(r) && !unicode.In(r, unicode.Zs, unicode.M, unicode.Other_Default_Ignorable_Code_Point)
}

// UpdateLabels applies removals, then additions, to the current metadata.
// It normalizes add and remove in place and reports whether it wrote metadata.
// A rejected edit writes nothing.
func UpdateLabels(metaDir, id string, add, remove []string) ([]string, bool, error) {
	if err := ValidateID(id); err != nil {
		return nil, false, err
	}
	for _, labels := range [][]string{add, remove} {
		for i, name := range labels {
			label, err := NormalizeLabel(name)
			if err != nil {
				return nil, false, err
			}
			labels[i] = label
		}
	}
	defer metaLocks.Lock(id)()
	m, err := readMetaStrict(metaDir, id)
	if err != nil {
		return nil, false, err
	}
	before := len(m.Labels)
	m.Labels = slices.DeleteFunc(m.Labels, func(name string) bool { return slices.Contains(remove, name) })
	changed := len(m.Labels) != before
	for _, name := range add {
		if slices.Contains(m.Labels, name) {
			continue
		}
		if len(m.Labels) >= maxLabels {
			return nil, false, ErrInvalidLabel
		}
		m.Labels = append(m.Labels, name)
		changed = true
	}
	if changed {
		slices.Sort(m.Labels)
		if err := writeMeta(metaDir, id, m); err != nil {
			return nil, false, err
		}
	}
	return m.Labels, changed, nil
}
