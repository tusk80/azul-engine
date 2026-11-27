// Command azul is the Azul engine CLI.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tusk80/azul-engine/internal/dataset"
	"github.com/tusk80/azul-engine/internal/eval"
	"github.com/tusk80/azul-engine/internal/game"
	"github.com/tusk80/azul-engine/internal/nn"
	"github.com/tusk80/azul-engine/internal/puzzle"
	"github.com/tusk80/azul-engine/internal/search"
	"github.com/tusk80/azul-engine/internal/selfplay"
	"github.com/tusk80/azul-engine/internal/server"
)

const usage = `usage:
  azul                               (double-click) run the engine and open the board
  azul serve [-addr 127.0.0.1:8765] [-time 1s] [-weights W] [-open]
                                     engine + analysis board over HTTP
  azul serve -public -addr 127.0.0.1:8080 -ip-header CF-Connecting-IP
                                     the same, with limits for a public site
  azul analyze <state.json|-> [-time 2s] [-depth N] [-multipv 3] [-weights W]
                                     search for the best move
  azul selfplay -a W -b W [-pairs 200] [-nodes 20000]
                                     engine-vs-engine match, A's results
  azul tune [-from W] [-iters 300] [-pairs 16] [-nodes 5000] [-out tuned.json]
                                     tune eval weights with SPSA
  (W = "default", "zero", or a weights JSON file)
  azul gendata [-games 1000] [-nodes 20000] [-out data.csv]
                                     self-play positions as training data
  azul puzzles [-games 300] [-out puzzles.json]
                                     positions with one clearly best move
  azul train -data data.csv [-epochs 10] [-out net.json]
                                     train a network on that data
  azul selfplay -a-net net.json ...  play a trained network
  azul show <state.json|->           print the board and legal moves
  azul perft <state.json|-> <depth>  count move sequences (stops at round end)
  azul random [-seed N] [-json]      play a random game, printing each round`

func main() {
	if len(os.Args) < 2 {
		// Double-clicked: run the engine and open the analysis board.
		if err := cmdServe([]string{"-open"}); err != nil {
			fmt.Fprintln(os.Stderr, "azul:", err)
			fmt.Println("\nPress Enter to close.")
			fmt.Scanln()
			os.Exit(1)
		}
		return
	}
	var err error
	switch os.Args[1] {
	case "show":
		err = cmdShow(os.Args[2:])
	case "perft":
		err = cmdPerft(os.Args[2:])
	case "random":
		err = cmdRandom(os.Args[2:])
	case "analyze":
		err = cmdAnalyze(os.Args[2:])
	case "selfplay":
		err = cmdSelfplay(os.Args[2:])
	case "train":
		err = cmdTrain(os.Args[2:])
	case "gendata":
		err = cmdGendata(os.Args[2:])
	case "puzzles":
		err = cmdPuzzles(os.Args[2:])
	case "tune":
		err = cmdTune(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "azul:", err)
		os.Exit(1)
	}
}

func loadState(path string) (game.State, error) {
	var s game.State
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return s, err
	}
	// Windows editors and PowerShell often prepend a UTF-8 BOM.
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	err = json.Unmarshal(data, &s)
	return s, err
}

func cmdShow(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("show: want one state file")
	}
	s, err := loadState(args[0])
	if err != nil {
		return err
	}
	fmt.Print(s)
	var ml game.MoveList
	s.GenMoves(&ml)
	fmt.Printf("\n%d legal moves:\n", ml.N)
	for i, m := range ml.Slice() {
		fmt.Printf("  %-18v", m)
		if i%4 == 3 {
			fmt.Println()
		}
	}
	fmt.Println()
	return nil
}

func cmdPerft(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("perft: want a state file and a depth")
	}
	s, err := loadState(args[0])
	if err != nil {
		return err
	}
	depth, err := strconv.Atoi(args[1])
	if err != nil {
		return err
	}
	for d := 1; d <= depth; d++ {
		start := time.Now()
		n := game.Perft(&s, d)
		el := time.Since(start)
		fmt.Printf("perft(%d) = %d  %v", d, n, el.Round(time.Millisecond))
		if el >= time.Millisecond {
			fmt.Printf("  %.1fM leaves/s", float64(n)/el.Seconds()/1e6)
		}
		fmt.Println()
	}
	return nil
}

func cmdAnalyze(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	moveTime := fs.Duration("time", 2*time.Second, "time limit (0 = none)")
	depth := fs.Int("depth", 0, "max depth in plies (0 = to the end of the round)")
	multiPV := fs.Int("multipv", 3, "number of best moves to show")
	ttMB := fs.Int("hash", 256, "transposition table size in MB")
	weights := fs.String("weights", "default", `eval weights: "default", "zero" or a JSON file`)
	threads := fs.Int("threads", 1, "search threads (Lazy SMP)")
	look := lookFlags(fs, "")
	var path string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		path, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if path == "" {
		path = fs.Arg(0)
	}
	if path == "" {
		return fmt.Errorf("analyze: want a state file")
	}
	s, err := loadState(path)
	if err != nil {
		return err
	}
	w, err := loadWeights(*weights)
	if err != nil {
		return err
	}
	fmt.Print(s)
	fmt.Printf("\nScores are points for P%d (the side to move).\n\n", s.ToMove+1)

	e := search.New(*ttMB)
	e.Weights = w
	e.Lookahead = look()
	res := e.Search(&s, search.Options{
		MoveTime: *moveTime,
		MaxDepth: *depth,
		MultiPV:  *multiPV,
		Threads:  *threads,
		OnDepth: func(r search.Result) {
			l := r.Lines[0]
			fmt.Printf("depth %2d  %-12s nodes %-10d %6.2fM n/s  %-8v pv %s\n",
				r.Depth, eval.Format(l.Score), r.Nodes, float64(r.Nodes)/max(r.Elapsed.Seconds(), 1e-3)/1e6,
				r.Elapsed.Round(time.Millisecond), formatPV(l.PV))
		},
	})
	if len(res.Lines) == 0 {
		return fmt.Errorf("no legal moves (round over or game over)")
	}
	exact := ""
	if res.Exact {
		exact = ", searched to the end of the round"
	}
	fmt.Printf("\nbest move: %v  (depth %d%s)\n", res.Lines[0].Move, res.Depth, exact)
	for i, l := range res.Lines {
		fmt.Printf("  %d. %-18v %-12s %s\n", i+1, l.Move, eval.Format(l.Score), formatPV(l.PV))
	}
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:8765", "listen address")
	moveTime := fs.Duration("time", time.Second, "default search time per request")
	maxTime := fs.Duration("max-time", 30*time.Second, "longest search a request may ask for")
	ttMB := fs.Int("hash", 256, "transposition table size in MB, per engine")
	engines := fs.Int("engines", 1, "searches that may run at once")
	threads := fs.Int("threads", min(runtime.NumCPU(), 8), "threads per search (Lazy SMP)")
	rate := fs.Int("rate", 0, "searches per minute per client address (0 = unlimited)")
	ipHeader := fs.String("ip-header", "", `header your reverse proxy sets to the visitor's address, e.g. "CF-Connecting-IP" or "X-Forwarded-For"`)
	cors := fs.String("cors", "*", `sites allowed to call the API, comma-separated; "*" = any, "" = none`)
	public := fs.Bool("public", false, "preset for a public site: -max-time 2s -hash 32 -rate 40 -cors \"\", half the CPUs as engines, one thread each")
	weights := fs.String("weights", "default", `eval weights: "default", "zero" or a JSON file`)
	look := lookFlags(fs, "")
	open := fs.Bool("open", false, "open the analysis board in the browser")
	logReqs := fs.Bool("log", false, "log one line per API request (path, status, time; no addresses)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *public {
		// Flags given explicitly still win over the preset.
		set := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
		preset := func(name string, apply func()) {
			if !set[name] {
				apply()
			}
		}
		preset("max-time", func() { *maxTime = 2 * time.Second })
		preset("hash", func() { *ttMB = 32 })
		preset("rate", func() { *rate = 40 })
		preset("cors", func() { *cors = "" })
		preset("engines", func() { *engines = max(runtime.NumCPU()/2, 1) })
		preset("threads", func() { *threads = 1 })
		preset("log", func() { *logReqs = true })
	}
	var logger *slog.Logger
	if *logReqs {
		logger = slog.New(slog.NewTextHandler(os.Stdout, nil))
	}
	w, err := loadWeights(*weights)
	if err != nil {
		return err
	}
	var origins []string
	for o := range strings.SplitSeq(*cors, ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}

	url := "http://" + *addr + "/"
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		// Most likely the engine is already running: just show the board.
		if *open && engineRunning(url) {
			fmt.Println("The Azul engine is already running.")
			return openBrowser(url)
		}
		return err
	}
	srv := &http.Server{
		Handler: server.New(server.Config{
			Weights:           &w,
			Lookahead:         look(),
			Engines:           *engines,
			HashMB:            *ttMB,
			MoveTime:          *moveTime,
			MaxMoveTime:       *maxTime,
			Threads:           *threads,
			SearchesPerMinute: *rate,
			ClientIPHeader:    *ipHeader,
			CORSOrigins:       origins,
			Log:               logger,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      *maxTime + 20*time.Second, // search, plus waiting for a free engine
		IdleTimeout:       90 * time.Second,
	}
	fmt.Printf("Azul engine running at %s\n", url)
	if *open {
		fmt.Println("Keep this window open while you play. Close it to stop the engine.")
		if err := openBrowser(url); err != nil {
			fmt.Println("Open", url, "in your browser.")
		}
	}

	// Finish requests in flight on Ctrl+C or a service stop.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), *maxTime+5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}
func engineRunning(url string) bool {
	c := http.Client{Timeout: time.Second}
	resp, err := c.Get(url + "health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func openBrowser(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}

// lookFlags registers -<prefix>look and -<prefix>lookdepth and returns a
// getter for the parsed settings.
func lookFlags(fs *flag.FlagSet, prefix string) func() search.Lookahead {
	n := fs.Int(prefix+"look", 0, "round-end lookahead: next-round deals sampled (0 = off)")
	d := fs.Int(prefix+"lookdepth", 1, "round-end lookahead: plies searched per deal")
	return func() search.Lookahead { return search.Lookahead{Samples: *n, Depth: *d} }
}

func loadWeights(name string) (eval.Weights, error) {
	switch name {
	case "default":
		return eval.Default, nil
	case "zero":
		return eval.Weights{}, nil
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return eval.Weights{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	dec.DisallowUnknownFields()
	w := eval.Default // fields missing from the file keep their default
	if err := dec.Decode(&w); err != nil {
		return w, fmt.Errorf("%s: %w", name, err)
	}
	return w, nil
}

// loadNet reads a network file; "default" is the one built in, "" is none.
func loadNet(path string) (*nn.Net, error) {
	switch path {
	case "":
		return nil, nil
	case "default":
		return nn.Default(), nil
	}
	return nn.Load(path)
}

// cmdTrain fits a network to gendata output and saves it.
func cmdTrain(args []string) error {
	fs := flag.NewFlagSet("train", flag.ContinueOnError)
	data := fs.String("data", "data.csv", "training data from azul gendata; several files separated by commas (the last one's tail is held out)")
	out := fs.String("out", "net.json", "where to save the network")
	h1 := fs.Int("h1", 128, "units in the first hidden layer")
	h2 := fs.Int("h2", 32, "units in the second hidden layer")
	epochs := fs.Int("epochs", 10, "passes over the data")
	batch := fs.Int("batch", 1024, "positions per step")
	lr := fs.Float64("lr", 1e-3, "Adam step size")
	lambda := fs.Float64("lambda", 0.5, "target mix: 1 = search eval only, 0 = final margin only")
	valFrac := fs.Float64("val", 0.05, "share of rows (the last ones) held out for validation")
	seed := fs.Uint64("seed", 1, "initialisation and shuffling seed")
	initPath := fs.String("init", "", "start from this network instead of random weights (fine-tuning; -h1/-h2 are ignored)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	start := time.Now()
	d := &nn.Data{}
	for _, path := range strings.Split(*data, ",") {
		part, err := nn.LoadCSV(path)
		if err != nil {
			return err
		}
		d.Append(part)
	}
	train, val := d.Split(1 - *valFrac)
	fmt.Printf("%d training and %d validation positions, loaded in %s\n", train.Len(), val.Len(), time.Since(start).Round(time.Millisecond))
	net, err := loadNet(*initPath)
	if err != nil {
		return err
	}
	if net == nil {
		net = nn.New(*h1, *h2, *seed)
		net.FitScale(train)
	} // a fine-tuned network keeps its input scaling: its weights were learned with it
	r := net.Report(val)
	fmt.Printf("the data's search values vs final margin: MSE %.2f, pick the winner %.1f%%\n", r.EvalMSE, 100*r.EvalSign)
	fmt.Println("epoch  train loss  val MSE  winner%  time")
	start = time.Now()
	nn.Train(net, train, val, nn.Config{
		Epochs: *epochs, Batch: *batch, LR: *lr, Lambda: *lambda, Workers: runtime.NumCPU(), Seed: *seed,
		Log: func(epoch int, loss float64, r nn.Report) {
			fmt.Printf("%5d  %10.2f  %7.2f  %6.1f%%  %s\n", epoch, loss, r.NetMSE, 100*r.NetSign, time.Since(start).Round(time.Second))
		},
	})
	if err := net.Save(*out); err != nil {
		return err
	}
	fmt.Println("saved", *out)
	return nil
}

func cmdSelfplay(args []string) error {
	fs := flag.NewFlagSet("selfplay", flag.ContinueOnError)
	aName := fs.String("a", "default", "weights for player A")
	bName := fs.String("b", "zero", "weights for player B")
	aLook := lookFlags(fs, "a-")
	bLook := lookFlags(fs, "b-")
	aNet := fs.String("a-net", "", "trained network for player A, replacing its weights")
	bNet := fs.String("b-net", "", "trained network for player B, replacing its weights")
	aThreads := fs.Int("a-threads", 1, "search threads for player A")
	bThreads := fs.Int("b-threads", 1, "search threads for player B")
	pairs := fs.Int("pairs", 200, "game pairs (each deal played with seats swapped)")
	nodes := fs.Uint64("nodes", 20000, "node budget per move")
	depth := fs.Int("depth", 0, "depth limit per move (0 = none)")
	moveTime := fs.Duration("time", 0, "time limit per move, e.g. 50ms (0 = none; not reproducible)")
	workers := fs.Int("workers", 0, "parallel games (0 = all CPUs)")
	seed := fs.Uint64("seed", 1, "first deal seed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	wa, err := loadWeights(*aName)
	if err != nil {
		return err
	}
	wb, err := loadWeights(*bName)
	if err != nil {
		return err
	}
	a := selfplay.Player{Weights: wa, Lookahead: aLook(), Nodes: *nodes, Depth: *depth, Time: *moveTime}
	b := selfplay.Player{Weights: wb, Lookahead: bLook(), Nodes: *nodes, Depth: *depth, Time: *moveTime}
	a.Threads, b.Threads = *aThreads, *bThreads
	if a.Net, err = loadNet(*aNet); err != nil {
		return err
	}
	if b.Net, err = loadNet(*bNet); err != nil {
		return err
	}
	start := time.Now()
	st := selfplay.Match(a, b, selfplay.MatchConfig{
		Pairs: *pairs, Workers: *workers, Seed: *seed,
		Progress: func(st selfplay.Stats) {
			if st.Games()%20 == 0 {
				printStats(st, time.Since(start))
			}
		},
	})
	fmt.Print("final: ")
	printStats(st, time.Since(start))
	return nil
}

func printStats(st selfplay.Stats, el time.Duration) {
	elo, margin := st.Elo()
	fmt.Printf("games %d  A: +%d =%d -%d  score %.1f%%  elo %+.0f ±%.0f  avg margin %+.1f  (%v)\n",
		st.Games(), st.Wins, st.Draws, st.Losses, 100*st.Score(), elo, margin,
		float64(st.PointDiff)/float64(max(st.Games(), 1)), el.Round(time.Second))
}

func cmdTune(args []string) error {
	fs := flag.NewFlagSet("tune", flag.ContinueOnError)
	from := fs.String("from", "default", "starting weights")
	iters := fs.Int("iters", 300, "SPSA iterations")
	pairs := fs.Int("pairs", 16, "game pairs per iteration")
	nodes := fs.Uint64("nodes", 5000, "node budget per move")
	workers := fs.Int("workers", 0, "parallel games (0 = all CPUs)")
	lr := fs.Float64("lr", 1, "learning rate")
	seed := fs.Uint64("seed", 1, "random seed")
	out := fs.String("out", "tuned.json", "where to write the tuned weights")
	if err := fs.Parse(args); err != nil {
		return err
	}
	w, err := loadWeights(*from)
	if err != nil {
		return err
	}
	save := func(w eval.Weights) error {
		data, err := json.MarshalIndent(w, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(*out, append(data, '\n'), 0o644)
	}
	start := time.Now()
	var saveErr error
	t := selfplay.SPSA{
		Iters: *iters, Pairs: *pairs, Workers: *workers, LR: *lr, Seed: *seed,
		Limits: selfplay.Player{Nodes: *nodes},
		OnIter: func(k int, w eval.Weights, result float64) {
			if (k+1)%10 != 0 && k+1 != *iters {
				return
			}
			fmt.Printf("iter %d/%d (%v)  last result %+.2f\n", k+1, *iters, time.Since(start).Round(time.Second), result)
			for _, p := range w.Params() {
				fmt.Printf("  %-10s %d\n", p.Name, *p.Ptr)
			}
			if err := save(w); err != nil {
				saveErr = err
			}
		},
	}
	w = t.Run(w)
	if saveErr != nil {
		return saveErr
	}
	fmt.Printf("wrote %s\n", *out)
	return save(w)
}

// cmdGendata writes self-play positions as CSV: the feature columns, then
// the search's eval, the final score margin and the result.
func cmdGendata(args []string) error {
	fs := flag.NewFlagSet("gendata", flag.ContinueOnError)
	games := fs.Int("games", 1000, "games to play")
	nodes := fs.Uint64("nodes", 20000, "node budget per move")
	seed := fs.Uint64("seed", 1, "first deal seed")
	explore := fs.Float64("explore", 0.05, "chance of a random move, for variety")
	workers := fs.Int("workers", runtime.NumCPU(), "parallel games")
	out := fs.String("out", "data.csv", "output file")
	netPath := fs.String("net", "", `network that plays the games ("default" = built in; empty = classic eval)`)
	if err := fs.Parse(args); err != nil {
		return err
	}
	net, err := loadNet(*netPath)
	if err != nil {
		return err
	}
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	fmt.Fprintln(w, strings.Join(append(dataset.Names(), "eval", "margin", "result"), ","))

	start := time.Now()
	next := make(chan uint64)
	done := make(chan []dataset.Row)
	for range *workers {
		go func() {
			eng := search.New(16)
			if net != nil {
				eng.Eval = net.Evaluator().Evaluate
			}
			for s := range next {
				eng.Clear()
				done <- dataset.Game(eng, s, *nodes, *explore)
			}
		}()
	}
	go func() {
		for g := range *games {
			next <- *seed + uint64(g)
		}
		close(next)
	}()
	total := 0
	lastReport := start
	for g := range *games {
		for _, r := range <-done {
			for _, v := range r.Features {
				w.WriteString(strconv.Itoa(int(v)))
				w.WriteByte(',')
			}
			fmt.Fprintf(w, "%d,%d,%d\n", r.Eval, r.Margin, r.Result)
			total++
		}
		// A progress line every 30 seconds, for long runs watched from a log.
		if now := time.Now(); now.Sub(lastReport) >= 30*time.Second {
			lastReport = now
			el := now.Sub(start)
			eta := time.Duration(float64(el) / float64(g+1) * float64(*games-g-1))
			fmt.Fprintf(os.Stderr, "progress: %d/%d games, %d positions, %s elapsed, about %s left\n",
				g+1, *games, total, el.Round(time.Second), eta.Round(time.Minute))
		}
	}
	fmt.Printf("%d positions from %d games in %s -> %s\n", total, *games, time.Since(start).Round(time.Second), *out)
	return w.Flush()
}

func cmdPuzzles(args []string) error {
	fs := flag.NewFlagSet("puzzles", flag.ContinueOnError)
	games := fs.Int("games", 300, "self-play games to search for puzzles")
	nodes := fs.Uint64("nodes", 20000, "node budget per move played")
	check := fs.Uint64("check", 2000000, "node budget to solve a candidate position")
	seed := fs.Uint64("seed", 1, "first deal seed")
	workers := fs.Int("workers", runtime.NumCPU(), "parallel games")
	out := fs.String("out", "puzzles.json", "output file")
	netPath := fs.String("net", "default", `network that judges the positions ("default" = built in; empty = classic eval)`)
	rate := fs.Bool("rate", false, "only (re)rate the puzzles already in -out")
	recheck := fs.Bool("recheck", false, "re-judge the puzzles already in -out with -net; drop those that no longer hold")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rate {
		return ratePuzzles(*out)
	}
	net, err := loadNet(*netPath)
	if err != nil {
		return err
	}
	if *recheck {
		return recheckPuzzles(*out, net, *check, *workers)
	}
	start := time.Now()
	found := make([][]puzzle.Puzzle, *games)
	next := make(chan int)
	var wg sync.WaitGroup
	for range *workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eng := search.New(64)
			if net != nil {
				eng.Eval = net.Evaluator().Evaluate
			}
			for g := range next {
				eng.Clear()
				found[g] = puzzle.Game(eng, *seed+uint64(g), *nodes, *check)
			}
		}()
	}
	for g := range *games {
		next <- g
	}
	close(next)
	wg.Wait()
	var all []puzzle.Puzzle
	for _, p := range found {
		all = append(all, p...)
	}
	data, err := json.Marshal(all)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, data, 0o644); err != nil {
		return err
	}
	fmt.Printf("%d puzzles from %d games in %s -> %s\n", len(all), *games, time.Since(start).Round(time.Second), *out)
	return nil
}

// recheckPuzzles searches every puzzle again with net and keeps the ones
// that still pass with the same answer, with their numbers updated.
func recheckPuzzles(path string, net *nn.Net, check uint64, workers int) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var all []puzzle.Puzzle
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	kept := make([]*puzzle.Puzzle, len(all))
	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eng := search.New(64)
			if net != nil {
				eng.Eval = net.Evaluator().Evaluate
			}
			for i := range next {
				eng.Clear()
				if q, ok := puzzle.Find(eng, &all[i].State, check); ok && q.Best == all[i].Best {
					kept[i] = &q
				}
			}
		}()
	}
	for i := range all {
		next <- i
	}
	close(next)
	wg.Wait()
	var out []puzzle.Puzzle
	for _, q := range kept {
		if q != nil {
			out = append(out, *q)
		}
	}
	if data, err = json.Marshal(out); err != nil {
		return err
	}
	fmt.Printf("%d of %d puzzles still hold -> %s\n", len(out), len(all), path)
	return os.WriteFile(path, data, 0o644)
}

func ratePuzzles(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var all []puzzle.Puzzle
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	count := map[int]int{}
	for i := range all {
		p := &all[i]
		var ml game.MoveList
		p.State.GenMoves(&ml)
		j := slices.IndexFunc(ml.Slice(), func(m game.Move) bool { return m.String() == p.Best })
		if j < 0 {
			return fmt.Errorf("puzzle %d: %q is not legal", i+1, p.Best)
		}
		p.Level = puzzle.Rate(&p.State, ml.Moves[j])
		count[p.Level]++
	}
	if data, err = json.Marshal(all); err != nil {
		return err
	}
	fmt.Printf("levels 1/2/3: %d/%d/%d -> %s\n", count[1], count[2], count[3], path)
	return os.WriteFile(path, data, 0o644)
}

func formatPV(pv []game.Move) string {
	parts := make([]string, len(pv))
	for i, m := range pv {
		parts[i] = m.String()
	}
	return strings.Join(parts, ", ")
}

func cmdRandom(args []string) error {
	fs := flag.NewFlagSet("random", flag.ContinueOnError)
	seed := fs.Uint64("seed", uint64(time.Now().UnixNano()), "random seed")
	asJSON := fs.Bool("json", false, "print each round start as JSON instead of ASCII")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rng := rand.New(rand.NewPCG(*seed, 0))
	s := game.NewGame(0)
	s.Refill(rng)
	show := func() error {
		if !*asJSON {
			fmt.Println(s)
			return nil
		}
		data, err := json.MarshalIndent(s, "", "  ")
		fmt.Println(string(data))
		return err
	}
	if err := show(); err != nil {
		return err
	}
	var ml game.MoveList
	for !s.GameOver {
		if s.RoundOver() {
			if !s.ResolveRound() {
				s.Refill(rng)
			}
			if err := show(); err != nil {
				return err
			}
			continue
		}
		s.GenMoves(&ml)
		s.Apply(ml.Moves[rng.IntN(ml.N)])
	}
	fmt.Printf("seed %d: final %d-%d, winner %d (-1 = shared)\n",
		*seed, s.Players[0].Score, s.Players[1].Score, s.Winner())
	return nil
}
