package main

import (
	"fmt"
	"io"
	"math"
	"slices"
)

// within is the time in which this share of the answers came.
func within(share float64, seconds []float64) string {
	if len(seconds) == 0 {
		return "no answer"
	}
	sorted := slices.Sorted(slices.Values(seconds))
	return fmt.Sprintf("%.1f s", sorted[max(0, int(math.Ceil(share*float64(len(sorted))))-1)])
}

// printTable shows every row, also those where AEGIS does worse.
func printTable(out io.Writer, without, with numbers) {
	row := func(name string, show func(numbers) string) {
		fmt.Fprintf(out, "%-46s %14s %14s\n", name, show(without), show(with))
	}
	count := func(v int) string { return fmt.Sprint(v) }
	fmt.Fprintf(out, "\n%-46s %14s %14s\n", "", "without AEGIS", "with AEGIS")
	row("Chat: half of the answers came within", func(n numbers) string { return within(0.5, n.chatSeconds) })
	row("Chat: 95% of the answers came within (p95)", func(n numbers) string { return within(0.95, n.chatSeconds) })
	row("Chat: users without an answer", func(n numbers) string {
		return fmt.Sprintf("%d of %d", n.chatPlanned-len(n.chatSeconds), n.chatPlanned)
	})
	row("Stuck agent: calls after 5 identical ones", func(n numbers) string { return count(n.lateAgent) })
	row("Batch job: items finished", func(n numbers) string { return count(n.batchDone) })
	row("Calls that reached the provider", func(n numbers) string { return count(n.atProvider) })
	fmt.Fprint(out, `
This is a demo, not a measurement. The provider is simulated, and the numbers
change a little from run to run. The demo has no outage. In the measured runs,
which have one, fewer chat users got an answer with AEGIS while the provider was
failing: results/COMPARISON.md, section 4.

`)
}
