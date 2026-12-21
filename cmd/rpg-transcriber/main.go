package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"syscall"

	"rpg-transcriber/internal/app"
	"rpg-transcriber/internal/campaign"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/glossary"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		help()
		return 0
	}
	switch args[0] {
	case "generate":
		fs := flag.NewFlagSet("generate", flag.ExitOnError)
		cfg, camp, zip, outSRT := str(fs, "config"), str(fs, "campaign"), str(fs, "audio-zip"), str(fs, "out-srt")
		progressAddr := fs.String("progress-addr", "127.0.0.1:0", "local live dashboard address")
		session, limit := sessionFlags(fs)
		fs.Parse(args[1:])
		if !validSessionFlags(fs, *session, *limit) {
			return app.ExitInput
		}
		ctx, gracefulStop, stop := generateContext()
		defer stop()
		return app.Generate(ctx, os.Stdout, app.GenerateOptions{ConfigPath: *cfg, Campaign: *camp, AudioZip: *zip, OutSRT: *outSRT, ProgressAddr: *progressAddr, Stop: gracefulStop, Session: *session, GlossaryLimit: *limit})
	case "diagnose":
		fs := flag.NewFlagSet("diagnose", flag.ExitOnError)
		cfg, camp, zip := str(fs, "config"), str(fs, "campaign"), str(fs, "audio-zip")
		session, limit := sessionFlags(fs)
		fs.Parse(args[1:])
		if !validSessionFlags(fs, *session, *limit) {
			return app.ExitInput
		}
		ctx, stop := commandContext()
		defer stop()
		return app.Diagnose(ctx, os.Stdout, app.DiagnoseOptions{ConfigPath: *cfg, Campaign: *camp, AudioZip: *zip, Session: *session, GlossaryLimit: *limit})
	case "stop":
		fs := flag.NewFlagSet("stop", flag.ExitOnError)
		progress := str(fs, "progress")
		fs.Parse(args[1:])
		stopPath, err := app.RequestStop(*progress)
		if err != nil {
			fmt.Println(err)
			return app.ExitInput
		}
		fmt.Printf("stop requested: %s\n", stopPath)
		return 0
	case "campaigns":
		if len(args) > 1 && args[1] == "list" {
			fs := flag.NewFlagSet("campaigns list", flag.ExitOnError)
			cfgp := str(fs, "config")
			fs.Parse(args[2:])
			cfg, err := config.Load(*cfgp)
			if err != nil {
				fmt.Println(err)
				return app.ExitInput
			}
			cs, err := campaign.Discover(cfg)
			if err != nil {
				fmt.Println(err)
				return app.ExitInput
			}
			sort.Slice(cs, func(i, j int) bool { return cs[i].DayNumber < cs[j].DayNumber })
			for _, c := range cs {
				fmt.Printf("%d %s - %s\t%s\n", c.DayNumber, c.Weekday, c.Title, c.Path)
			}
			return 0
		}
	case "glossary":
		return glossaryCmd(args[1:])
	}
	fmt.Println("unknown command")
	help()
	return 2
}

func str(fs *flag.FlagSet, name string) *string { return fs.String(name, "", "") }

func sessionFlags(fs *flag.FlagSet) (*int, *int) {
	return fs.Int("session", 0, "session number (required)"), fs.Int("glossary-limit", glossary.DefaultSessionLimit, "maximum selected names")
}

func validSessionFlags(fs *flag.FlagSet, session, limit int) bool {
	if session <= 0 || limit <= 0 || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "--session and --glossary-limit must be positive integers; --glossary-limit requires --session; no positional arguments allowed with session glossary")
		return false
	}
	return true
}

func commandContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func generateContext() (context.Context, <-chan struct{}, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	gracefulStop := make(chan struct{})
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		stopping := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-signals:
				if stopping {
					cancel()
					return
				}
				stopping = true
				close(gracefulStop)
				fmt.Fprintln(os.Stderr, "stop requested; draining active workers. Press Ctrl+C again to force exit.")
			}
		}
	}()
	stop := func() {
		signal.Stop(signals)
		cancel()
	}
	return ctx, gracefulStop, stop
}

func help() {
	fmt.Println(`rpg-transcriber commands:
	generate --config FILE --campaign NAME --audio-zip ZIP --out-srt FILE --session N [--glossary-limit N] [--progress-addr 127.0.0.1:0]
  diagnose --config FILE --campaign NAME --audio-zip ZIP --session N [--glossary-limit N]
  stop --progress PATH/transcription-progress.json (receipt need not exist yet)
  campaigns list --config FILE
  glossary list|add|edit|delete --config FILE --campaign NAME
  glossary preview --config FILE --campaign NAME --session N [--glossary-limit N]`)
}

func glossaryCmd(args []string) int {
	if len(args) == 0 {
		help()
		return 2
	}
	fs := flag.NewFlagSet("glossary "+args[0], flag.ExitOnError)
	if args[0] == "preview" {
		cfgp, campName := str(fs, "config"), str(fs, "campaign")
		session, limit := sessionFlags(fs)
		fs.Parse(args[1:])
		if !validSessionFlags(fs, *session, *limit) {
			return app.ExitInput
		}
		ctx, stop := commandContext()
		defer stop()
		if err := app.GlossaryPreview(ctx, os.Stdout, *cfgp, *campName, *session, *limit); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return app.ExitInput
		}
		return 0
	}
	cfgp, campName, name := str(fs, "config"), str(fs, "campaign"), str(fs, "name")
	line := fs.Int("line", 0, "")
	fs.Parse(args[1:])
	cfg, err := config.Load(*cfgp)
	if err != nil {
		fmt.Println(err)
		return app.ExitInput
	}
	camp, err := campaign.Match(cfg, *campName)
	if err != nil {
		fmt.Println(err)
		return app.ExitInput
	}
	chars, err := campaign.ParseCharacters(camp.CharactersPath)
	if err != nil {
		fmt.Println(err)
		return app.ExitCharacters
	}
	switch args[0] {
	case "list":
		entries, err := glossary.ReadEntries(camp.GlossaryPath)
		if err != nil {
			fmt.Println(err)
			return app.ExitInput
		}
		fmt.Print(glossary.FormatList(glossary.CharacterNames(chars), entries))
		return 0
	case "add":
		err = glossary.Add(camp.GlossaryPath, *name)
	case "edit":
		err = glossary.Edit(camp.GlossaryPath, *line, *name)
	case "delete":
		err = glossary.Delete(camp.GlossaryPath, *line)
	default:
		fmt.Println("unknown glossary command")
		return 2
	}
	if err != nil {
		fmt.Println(err)
		return app.ExitInput
	}
	fmt.Printf("updated %s\n", camp.GlossaryPath)
	return 0
}
