package main

import (
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/capacity"
)

func TestCPURetryBound(t *testing.T) {
	for _, validAt := range []int{1, 2, 4, 5, 6} {
		count := 0
		var waited time.Duration
		v := sampleCPU(func() capacity.CPU {
			count++
			return capacity.CPU{Measured: count == validAt}
		}, func(d time.Duration) { waited += d })
		if v.Measured != (validAt <= 5) || count != min(validAt, 5) || waited != time.Duration(count-1)*250*time.Millisecond || v.BusyPermille != 0 {
			t.Fatal(validAt, v, count, waited)
		}
	}
}
