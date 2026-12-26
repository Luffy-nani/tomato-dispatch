package main

import (
	"context"
	"errors"
	"math"
	"testing"
)

func TestShouldRecordWorkflowError(t *testing.T) {
	active, cancel := context.WithCancel(context.Background())
	canceled, cancelRun := context.WithCancel(context.Background())
	cancelRun()
	defer cancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{name: "active run error", ctx: active, err: errors.New("request failed"), want: true},
		{name: "active run without error", ctx: active, want: true},
		{name: "canceled run", ctx: canceled, err: errors.New("request failed"), want: false},
		{name: "request canceled during active run", ctx: active, err: context.Canceled, want: false},
		{name: "wrapped request cancellation", ctx: active, err: errors.Join(errors.New("request failed"), context.Canceled), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldRecordWorkflowError(tt.ctx, tt.err); got != tt.want {
				t.Fatalf("shouldRecordWorkflowError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStepTowards(t *testing.T) {
	tests := []struct {
		name    string
		current point
		target  point
		maxKM   float64
		want    point
	}{
		{
			name:    "reaches nearby target",
			current: point{Lat: 17, Lng: 78},
			target:  point{Lat: 17.001, Lng: 78.001},
			maxKM:   1,
			want:    point{Lat: 17.001, Lng: 78.001},
		},
		{
			name:    "stays at target",
			current: point{Lat: 17, Lng: 78},
			target:  point{Lat: 17, Lng: 78},
			maxKM:   1,
			want:    point{Lat: 17, Lng: 78},
		},
		{
			name:    "does not move for a non-positive step",
			current: point{Lat: 17, Lng: 78},
			target:  point{Lat: 18, Lng: 79},
			maxKM:   0,
			want:    point{Lat: 17, Lng: 78},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stepTowards(tt.current, tt.target, tt.maxKM); got != tt.want {
				t.Fatalf("stepTowards() = %#v, want %#v", got, tt.want)
			}
		})
	}

	start := point{Lat: 0, Lng: 0}
	end := point{Lat: 0, Lng: 1}
	got := stepTowards(start, end, 10)
	if distance := distanceKM(start, got); math.Abs(distance-10) > 0.01 {
		t.Fatalf("step length = %.3f km, want 10 km", distance)
	}
	if distanceKM(got, end) >= distanceKM(start, end) {
		t.Fatal("stepTowards() did not move closer to target")
	}
}

func TestPercentile(t *testing.T) {
	values := []float64{40, 10, 30, 20}
	tests := []struct {
		name string
		p    float64
		want float64
	}{
		{name: "median", p: 0.5, want: 20},
		{name: "ninety fifth", p: 0.95, want: 40},
		{name: "lower bound", p: 0, want: 10},
		{name: "upper bound", p: 1, want: 40},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := percentile(values, tt.p); got != tt.want {
				t.Fatalf("percentile(%v, %v) = %v, want %v", values, tt.p, got, tt.want)
			}
		})
	}
	if got := percentile(nil, 0.95); got != 0 {
		t.Fatalf("percentile(nil, 0.95) = %v, want 0", got)
	}
	if values[0] != 40 {
		t.Fatalf("percentile mutated input: %v", values)
	}
}
