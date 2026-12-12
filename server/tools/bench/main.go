// Command bench runs open-loop, HdrHistogram, Zipfian performance and P1 stability benchmarks
// for Memoh OSS scenarios (S1, S4, S5) against either an external stack or an embedded durable PG18 stack.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/felinics/memoh/v2/server/tools/bench/benchlib"
)

func main() {
	os.Exit(runMain())
}

func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := runCLI(ctx, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "oss-bench: %v\n", err)
		return 1
	}
	return 0
}

func runCLI(ctx context.Context, args []string) error {
	var opts benchlib.CLIOptions
	fs := flag.NewFlagSet("oss-bench", flag.ContinueOnError)
	benchlib.RegisterFlags(fs, &opts)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := opts.Validate(); err != nil {
		return err
	}

	report, err := runOSSBenchmarks(ctx, opts)
	if err != nil {
		return err
	}
	benchlib.WriteSummaryTable(os.Stdout, report)
	if err := benchlib.WriteJSONReport(opts.JSONOut, report); err != nil {
		return err
	}
	if err := benchlib.WriteBenchstatReport(opts.BenchstatOut, report); err != nil {
		return err
	}
	if opts.EnforceP1 && !report.AllP1Passed {
		return errors.New("one or more scenarios failed P1 stability gate")
	}
	return nil
}
