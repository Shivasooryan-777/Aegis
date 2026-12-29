// Command compare makes the runs of the before and after comparison, one at a
// time, and turns their result files into tables.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
)

const usage = `compare list                 the runs in order, and which are done
compare run <name>           make one run
compare run <name> -again    repeat a run that was not valid
compare try <name>           a 10-second trial with seed 101
compare settings             start AEGIS once with each settings file; sends nothing
compare tables               tables from results/comparison
compare known                check the tables against figures that were reported before
compare metrics list         the same for the runs with the metrics page (results/metrics)
compare metrics run <name> [-again]
compare metrics tables
compare plaincap list        the same for the runs with a plain cap on calls (results/plaincap)
compare plaincap run <name> [-again]
compare plaincap try         10 s through the plain cap with seed 101
compare plaincap tables`

func main() {
	// Ctrl+C cancels this context. The run then ends, and every program that
	// was started for it is stopped.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := command(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "compare:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string, out io.Writer) error {
	r := newRunner(out)
	if len(args) > 0 && args[0] == "metrics" {
		return metricsCommand(ctx, args[1:], out)
	}
	if len(args) > 0 && args[0] == "plaincap" {
		return capCommand(ctx, args[1:], out)
	}
	switch {
	case len(args) == 1 && args[0] == "list":
		return printPlan(out, plan(), r.out)
	case len(args) == 2 && args[0] == "run":
		return r.runPlanned(ctx, args[1], false)
	case len(args) == 3 && args[0] == "run" && args[2] == "-again":
		return r.runPlanned(ctx, args[1], true)
	case len(args) == 2 && args[0] == "try":
		j, at := find(tries(), args[1])
		if at < 0 {
			return errors.New("the tries are try-with, try-delay-short, try-delay-long and try-delay-large")
		}
		r.out = filepath.Join(r.raw, "tries")
		return r.do(ctx, j, false, true, nil)
	case len(args) == 1 && args[0] == "settings":
		return r.checkSettings(ctx)
	case len(args) == 1 && args[0] == "tables":
		return printTables(out, r.out, filepath.Join("results", "runs"))
	case len(args) == 1 && args[0] == "known":
		return checkKnown(out, filepath.Join("results", "runs"))
	}
	return errors.New("usage:\n" + usage)
}

func printPlan(out io.Writer, list []job, folder string) error {
	earlier, err := loadRecords(folder)
	if err != nil {
		return err
	}
	state := map[string]string{}
	for _, rec := range earlier {
		state[rec.loadedFor] = "not valid"
		if rec.Valid {
			state[rec.loadedFor] = "valid"
		}
	}
	for i, j := range list {
		text := state[fileFor(j.Name, false)]
		if text == "" {
			text = "-"
		}
		if again := state[fileFor(j.Name, true)]; again != "" {
			text += ", repeat: " + again
		}
		fmt.Fprintf(out, "%2d  %-22s %s\n", i+1, j.Name, text)
	}
	return nil
}
