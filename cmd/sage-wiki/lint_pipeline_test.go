package main

import (
	"reflect"
	"testing"

	"github.com/xoai/sage-wiki/internal/compiler"
)

func TestParseSelection(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		max     int
		want    []int
		wantErr bool
	}{
		{name: "empty cancels", input: "", max: 5, want: nil},
		{name: "quit cancels", input: "q", max: 5, want: nil},
		{name: "all lowercase", input: "all", max: 3, want: []int{0, 1, 2}},
		{name: "all uppercase", input: "ALL", max: 2, want: []int{0, 1}},
		{name: "single item", input: "2", max: 4, want: []int{1}},
		{name: "comma list unsorted dedup", input: "3, 1, 3", max: 4, want: []int{0, 2}},
		{name: "range", input: "2-4", max: 5, want: []int{1, 2, 3}},
		{name: "mixed range and single", input: "1,3-4", max: 5, want: []int{0, 2, 3}},
		{name: "out of range zero", input: "0", max: 3, wantErr: true},
		{name: "out of range high", input: "6", max: 5, wantErr: true},
		{name: "reversed range", input: "4-2", max: 5, wantErr: true},
		{name: "invalid token", input: "abc", max: 5, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compiler.ParseSelection(tc.input, tc.max)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got %v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.input, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseSelection(%q, %d) = %v, want %v", tc.input, tc.max, got, tc.want)
			}
		})
	}
}
