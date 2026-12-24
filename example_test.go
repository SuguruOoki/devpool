package devpool_test

import (
	"fmt"
	"time"

	"github.com/SuguruOoki/devpool"
)

func ExamplePool() {
	now := time.Unix(1700000000, 0)
	idle := 0
	host := devpool.Host{ObservedAt: now, Pressure: devpool.Normal,
		PhysicalMiB: 8192, UsedMiB: 2048, PhysicalCores: 8,
		ActiveCores: 8, LogicalCores: 8, CPUBusyPermille: &idle}
	pool, err := devpool.New(devpool.Config{MaxConcurrent: 2})
	if err != nil {
		panic(err)
	}
	for range 2 {
		if _, err := pool.Submit(now, devpool.Request{MemoryMiB: 3072}); err != nil {
			panic(err)
		}
	}
	d, err := pool.Schedule(now, host)
	if err != nil {
		panic(err)
	}
	fmt.Println(d.Start, d.Waiting[0].Reason)
	// In a real executor wait for the process to exit before releasing it.
	if err := pool.Finish(now, d.Start[0], devpool.Succeeded); err != nil {
		panic(err)
	}
	d, err = pool.Schedule(now, host)
	if err != nil {
		panic(err)
	}
	fmt.Println(d.Start)
	if err := pool.Finish(now, d.Start[0], devpool.Succeeded); err != nil {
		panic(err)
	}
	// Output:
	// [1] memory_budget
	// [2]
}
