package singlestore

import "strings"

var queryBucketSizes = []int{1, 4, 16, 64, 128, 256}

// paddedBucketSize rounds n up to a small set of fixed widths so SingleStore
// compiles one plan per bucket instead of one per exact list length.
func paddedBucketSize(n int) int {
	if n <= 0 {
		return 0
	}
	for _, size := range queryBucketSizes {
		if n <= size {
			return size
		}
	}
	return n
}

// padStrings pads a non-empty slice to paddedBucketSize(len(values)) by
// repeating values[0], which is idempotent for both IN (...) and NOT IN (...).
func padStrings(values []string) []string {
	if len(values) == 0 {
		return values
	}
	target := paddedBucketSize(len(values))
	if target == len(values) {
		return values
	}
	out := make([]string, target)
	copy(out, values)
	for i := len(values); i < target; i++ {
		out[i] = values[0]
	}
	return out
}

// paddedPlaceholders returns paddedBucketSize(n) comma-separated "?" marks.
func paddedPlaceholders(n int) string {
	target := paddedBucketSize(n)
	if target <= 0 {
		return ""
	}
	marks := make([]string, target)
	for i := range marks {
		marks[i] = "?"
	}
	return strings.Join(marks, ",")
}
