package util

import "reflect"

type DiffValue struct {
	Left  any
	Right any
}

// MapDiff returns the entries that differ between a and b, including keys present in only one of them.
func MapDiff[K comparable, V any](a, b map[K]V) map[K]DiffValue {
	c := make(map[K]DiffValue)
	for k, v := range a {
		if bv, ok := b[k]; !ok {
			c[k] = DiffValue{Left: v}
		} else if !reflect.DeepEqual(v, bv) {
			c[k] = DiffValue{v, bv}
		}
	}
	for k, bv := range b {
		if _, ok := a[k]; !ok {
			c[k] = DiffValue{Right: bv}
		}
	}
	return c
}
