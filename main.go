package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cmarin001/dex-recon-feed/evm"
 "github.com/cmarin001/dex-recon-feed/pkg/scheduler"
)

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func routes(c *collector) *http.ServeMux { return serviceRoutes(c, nil) }

func serviceRoutes(c *collector, feed *evm.Feed) *http.ServeMux {
	mux := http.NewServeMux()
	registerEvidenceV3(mux, c, feed)
	registerCandidatesV4(mux, c)
    if c.production!=nil {
        mux.HandleFunc("GET /v5/evidence/{chain}/{pool}/{asset}",c.production.diagnostics)
        mux.HandleFunc("GET /v5/metrics",c.production.metrics)
    }
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		now:=time.Now()
        ready := c.ready(now) || feed != nil && feed.Ready(now)
        if c.production!=nil {
            for chain:=range c.production.chains {ready=ready || c.production.chainReady(chain,now)}
        }
		status := 200
		if !ready {
			status = 503
		}
		writeJSON(w, status, map[string]bool{"ready": ready})
	})
	mux.HandleFunc("GET /v1/pools/{chain}/{pool}", func(w http.ResponseWriter, r *http.Request) {
		chain, pool := r.PathValue("chain"), r.PathValue("pool")
		query := r.URL.Query()
		mint, side := query.Get("tracked_mint"), query.Get("side")
		if chain != "solana" || !address.MatchString(pool) || (mint != "" || side != "") &&
			(!address.MatchString(mint) || side != "base" && side != "quote") ||
			len(query["tracked_mint"]) > 1 || len(query["side"]) > 1 {
			writeJSON(w, 400, errorEnvelope(failed("invalid_request")))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4250*time.Millisecond)
		defer cancel()
		row, err := c.resolve(ctx, pool, mint, side)
		if err != nil {
			var problem *failure
			if !errors.As(err, &problem) {
				problem = failed("provider_unavailable")
			}
			writeJSON(w, 503, errorEnvelope(problem))
			return
		}
		writeJSON(w, 200, row)
	})
	if feed != nil {
		serveEVM := func(w http.ResponseWriter, payload any, code string) {
			status := 200
			switch code {
			case "":
			case "unknown_pool", "unknown_chain":
				status = 404
			default:
				status = 503
			}
			if status != 200 {
				payload = map[string]any{"version": 2, "error": map[string]string{"code": code}}
			}
			writeJSON(w, status, payload)
		}
		mux.HandleFunc("GET /v2/evm/pools/{chain}/{pool}", func(w http.ResponseWriter, r *http.Request) {
			value, code := feed.Pool(r.PathValue("chain"), r.PathValue("pool"), time.Now())
			serveEVM(w, value, code)
		})
		mux.HandleFunc("GET /v2/evm/discovery/{chain}", func(w http.ResponseWriter, r *http.Request) {
			value, code := feed.Discoveries(r.PathValue("chain"), time.Now())
			serveEVM(w, value, code)
		})
	}
	return mux
}

func errorEnvelope(problem *failure) map[string]any {
	return map[string]any{"version": contractVersion, "error": problem}
}

func makeUpstream(id, host, auth, key string, perMinute, perDay int) *upstream {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxConnsPerHost = 2
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	return &upstream{id: id, host: host, authHeader: auth, key: key, perMinute: perMinute,
		perDay: perDay, client: client, slots: make(chan struct{}, 2)}
}

func run(ctx context.Context) error {
	listen := flag.String("listen", "127.0.0.1:8876", "listen address")
	plan := flag.String("coingecko", "off", "CoinGecko API plan: off or demo")
	dex := flag.Bool("dexscreener", false, "allow the DEX Screener exact-pool fallback")
	watch := flag.String("watch", "", "comma-separated Solana pool addresses, max 20")
	interval := flag.Duration("interval", time.Minute, "scheduled poll interval")
	maxAge := flag.Duration("max-age", 90*time.Second, "maximum evidence age")
	capacity := flag.Int("cache", 128, "cached provider/pool records")
	minuteBudget := flag.Int("requests-per-minute", 20, "maximum calls per minute, per provider")
	dayBudget := flag.Int("requests-per-day", 200, "maximum calls per UTC day, per provider, per process")
	capturePath := flag.String("capture", "", "new private JSONL file")
	replayPath := flag.String("replay", "", "offline JSONL file")
	candidatePath := flag.String("candidate-replay", "", "offline v4 candidate JSON array")
	maxFile := flag.Int64("max-file-bytes", 1<<20, "maximum capture or replay size")
	evmConfig := flag.String("evm-config", "", "optional EVM JSON configuration path")
	productionPath := flag.String("production-config","","free-only production acquisition configuration")
    ledgerPath := flag.String("quota-ledger","","persisted outbound coordinator state")
    initializeLedger := flag.Bool("initialize-quota-ledger",false,"initialize a new quota ledger and exit")
    flag.Parse()
    if *initializeLedger {
        if *ledgerPath=="" {return errors.New("quota_ledger_path_required")}
        return scheduler.Initialize(*ledgerPath)
    }
    if *productionPath!="" && (*plan!="off" || *dex || *watch!="" || *replayPath!="" ||
        *capturePath!="" || *candidatePath!="" || *evmConfig!="") {
        return errors.New("production_mode_disallows_legacy_outbound_paths")
    }
	if *interval < 30*time.Second || *maxAge <= 0 || *capacity < 1 || *capacity > 4096 ||
		*minuteBudget < 1 || *minuteBudget > 100 || *dayBudget < 1 || *maxFile < 1024 || *maxFile > 32<<20 {
		return errors.New("invalid poll, cache, request or file limit")
	}
	if *candidatePath != "" && (*replayPath == "" || !isLoopbackListener(*listen)) {
		return errors.New("candidate replay requires offline mark replay and a loopback listener")
	}
	var watched []string
	if *watch != "" {
		watched = strings.Split(*watch, ",")
		if len(watched) > 20 {
			return errors.New("watch supports at most 20 pools")
		}
		for _, pool := range watched {
			if !address.MatchString(pool) {
				return errors.New("invalid watched pool address")
			}
		}
	}
	var sources []provider
	var discovery discoveryProvider
	switch *plan {
	case "off":
	case "demo":
		host, header, env := "api.coingecko.com", "x-cg-demo-api-key", "COINGECKO_DEMO_API_KEY"
		key := os.Getenv(env)
		if key == "" {
			return fmt.Errorf("%s must be supplied for the selected plan", env)
		}
		primary := coingecko{makeUpstream("coingecko_"+*plan, host, header, key, *minuteBudget, *dayBudget)}
		sources = append(sources, primary)
		discovery = primary
	default:
		return errors.New("unknown CoinGecko plan")
	}
	if *dex {
		sources = append(sources, dexScreener{makeUpstream("dexscreener", "api.dexscreener.com", "", "", *minuteBudget, *dayBudget)})
	}
	if *replayPath != "" && (len(sources) > 0 || len(watched) > 0 || *capturePath != "" || *evmConfig != "") {
		return errors.New("replay cannot be combined with upstreams, watch polling, or capture")
	}
	if len(sources) == 0 && *replayPath == "" && *evmConfig == "" && *productionPath=="" {
		return errors.New("configure an upstream or a replay file")
	}
	var evmFeed *evm.Feed
	if *evmConfig != "" {
		var err error
		evmFeed, err = evm.Load(*evmConfig)
		if err != nil {
			return err
		}
	}
	c := newCollector(ctx, sources, *maxAge, *capacity)
    if *productionPath!="" {
        ledger,err:=scheduler.Open(*ledgerPath)
        if err!=nil{return err}
        defer ledger.Close()
        c.production,err=loadProduction(ctx,*productionPath,ledger)
        if err!=nil{return err}
        evmFeed=c.production.evm
    }
	if *replayPath != "" {
		file, err := os.Open(*replayPath)
		if err != nil {
			return err
		}
		c.replay, err = readReplay(file, *maxFile, *capacity)
		_ = file.Close()
		if err != nil {
			return err
		}
	}
	if *candidatePath != "" {
		file, err := os.Open(*candidatePath)
		if err != nil {
			return err
		}
		c.candidates, err = readCandidateReplay(file, *maxFile)
		_ = file.Close()
		if err != nil {
			return err
		}
	}
	if *capturePath != "" {
		file, err := os.OpenFile(*capturePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		c.capture = &capture{file: file, remaining: *maxFile}
		defer c.capture.close()
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if discovery != nil || len(watched) > 0 {
		go c.poll(ctx, discovery, watched, *interval)
	}
	if c.production!=nil {c.production.run(ctx)}
 if evmFeed != nil {
		evmFeed.Start(ctx)
	}
	server := &http.Server{Handler: serviceRoutes(c, evmFeed), ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second,
		WriteTimeout: 6 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8192,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	slog.Info("collector_listening", "address", listener.Addr().String())
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-done
	return nil
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("collector_failed", "error", err)
		os.Exit(1)
	}
}
