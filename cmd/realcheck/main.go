// Command realcheck sends a few small requests to a real provider through AEGIS,
// one at a time, and records what comes back. It is not a load test.
//
// Its limits hold whatever happens: at most 20 calls in a run, one run a day for
// each provider, at most 64 answer tokens asked for, and no call is ever repeated.
// If a provider reports more than 80 answer tokens, the run stops.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"text/tabwriter"
	"time"
)

func main() {
	// Ctrl+C cancels this context. The run then ends and AEGIS is stopped.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := command(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "realcheck:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string, getenv func(string) string, out, problems io.Writer) error {
	f := flag.NewFlagSet("realcheck", flag.ContinueOnError)
	f.SetOutput(problems)
	name := f.String("provider", "", "groq, openrouter or gemini")
	dry := f.Bool("dry-run", false, "show what would be sent; needs no key and no network")
	bodies := f.Bool("bodies", false, "with -dry-run: also show every request in full")
	var given limits
	f.IntVar(&given.RequestsPerMinute, "rpm", 0, "requests a minute, from your account's limits page")
	f.IntVar(&given.TokensPerMinute, "tpm", 0, "tokens a minute, from the same page")
	f.IntVar(&given.RequestsPerDay, "rpd", 0, "requests a day, from the same page")
	if err := f.Parse(args); err != nil {
		return err
	}
	p, ok := findProvider(*name)
	if !ok || f.NArg() > 0 {
		return errors.New("use -provider groq, -provider openrouter or -provider gemini")
	}
	c := &checker{p: p, limits: p.Usual, set: filepath.Join("scenarios", p.Settings), logs: filepath.Join(".cache", "realcheck"),
		store: store{folder: filepath.Join("results", "providers")}, out: out, now: time.Now, sleep: wait,
		aegis: startAegis, hashes: realHashes, through: plainTransport(), direct: plainTransport()}
	if given != (limits{}) {
		if given.RequestsPerMinute < 1 || given.TokensPerMinute < 1 || given.RequestsPerDay < 1 {
			return errors.New("-rpm, -tpm and -rpd have to be given together, each at least 1")
		}
		c.limits, c.given = given, true
	}
	c.short = c.limits.RequestsPerDay <= mostCalls
	if *dry {
		return c.dryRun(*bodies)
	}
	c.key = getenv(p.KeyName) // the only key that is read
	c.store.key = c.key
	return c.run(ctx)
}

// dryRun shows every request that a run would send now. It reads no key.
func (c *checker) dryRun(bodies bool) error {
	r, err := c.prepare()
	if err != nil {
		return err
	}
	f := flowOf(r.cfg)
	c.say("DRY RUN for %s: nothing is sent and no key is read.", c.p.Name)
	c.say("Address: %s", joined(c.p.URL))
	c.say("Limits assumed: %d requests and %d tokens a minute, %d requests a day.", c.limits.RequestsPerMinute, c.limits.TokensPerMinute, c.limits.RequestsPerDay)
	c.say("  From: %s.", c.limitsFrom())
	c.say("AEGIS lets through at most %.0f tokens (tank %d + refill %.0f) and %.1f requests (%d + %.1f) in any minute.",
		f.TokensAMinute, f.Tank, f.Refill, f.RequestsAMinute, f.RequestTank, f.RequestRefill)
	if len(r.earlier) > 0 {
		c.say("Earlier runs: %s. Only the missing calls are listed.", dates(r.earlier))
	}
	c.say("")
	t := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "no\tcall\ttext\tway\tmodel\tanswer limit\tbytes\tinput estimate\tworst case\tpause before")
	for i, k := range r.calls {
		way := "AEGIS"
		if k.Direct {
			way = "direct"
		}
		limit := fmt.Sprintf("%s %d", k.Field, k.Limit)
		if k.Field == "" {
			limit = fmt.Sprintf("none, AEGIS adds %d", k.Limit)
		}
		fmt.Fprintf(t, "%d\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\n", k.No, k.ID, k.Text, way, k.Model, limit, len(k.Body), estimate(k.Body), worst(k), r.wait[i])
	}
	if err := t.Flush(); err != nil {
		return err
	}
	c.say("")
	c.say("%d calls. The pauses take %s; the whole run may take at most %s.", len(r.calls), r.busy.Total, runDeadline)
	c.say("Most in any 60 s: %d requests, %d tokens by the estimate, %d if every text used %d times its estimate.",
		r.busy.Requests, r.busy.Estimated, r.busy.Worst, mostTimesEstimate)
	c.say("Worst case is %d times the estimate, the answer limit and %d tokens that the provider may add.", mostTimesEstimate, addedByProvider)
	if c.p.AskLimits && !c.given {
		c.say("A REAL RUN IS REFUSED until -rpm, -tpm and -rpd are given.")
	}
	if bodies {
		for _, k := range r.calls {
			c.say("\n--- %d %s\n%s", k.No, k.ID, k.Body)
		}
	}
	return nil
}
