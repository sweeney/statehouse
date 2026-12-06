package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sweeney/identity/common/auth"
	"github.com/sweeney/statehouse/internal/adapter"
	"github.com/sweeney/statehouse/internal/adapter/boiler"
	"github.com/sweeney/statehouse/internal/adapter/climate"
	"github.com/sweeney/statehouse/internal/adapter/intercom"
	"github.com/sweeney/statehouse/internal/adapter/meter"
	"github.com/sweeney/statehouse/internal/adapter/tanktemp"
	"github.com/sweeney/statehouse/internal/adapter/ups"
	"github.com/sweeney/statehouse/internal/adapter/washhouse"
	"github.com/sweeney/statehouse/internal/adapter/zigbee2mqtt"
	"github.com/sweeney/statehouse/internal/config"
	"github.com/sweeney/statehouse/internal/history"
	"github.com/sweeney/statehouse/internal/httpapi"
	"github.com/sweeney/statehouse/internal/influx"
	"github.com/sweeney/statehouse/internal/model"
	"github.com/sweeney/statehouse/internal/mqtt"
	"github.com/sweeney/statehouse/internal/state"
	"github.com/sweeney/statehouse/internal/testutil"
)

var version = "dev"

// recentLogEntries is how many events the recent log keeps, in memory and
// on disk: all /events/recent can serve, and all a restart reads back.
const recentLogEntries = 4096

func main() {
	configPath := flag.String("config", "/etc/statehouse/config.yaml", "path to YAML config")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("load config", "error", err)
		os.Exit(1)
	}
	// Refuse to start on an incomplete config rather than run in a degraded
	// shape that looks healthy. Checked before the remote overlay because
	// everything Validate covers is local.
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid config", "path", *configPath, "error", err)
		os.Exit(1)
	}

	// baseCfg is the local file plus defaults, before any remote config. On
	// SIGHUP the remote config is re-applied to a fresh copy of it, so entries
	// removed from a namespace don't linger across reloads.
	baseCfg := cfg

	// Devices, classes, adapters and behaviour come only from the config
	// service (see config.Config). Without them the service would run, report
	// healthy and do nothing useful, so a failed fetch stops startup; systemd
	// restarts it until the config service is reachable again.
	logger.Info("applying remote config", "url", cfg.RemoteConfig.BaseURL)
	remoteCfgFetcher := &config.Fetcher{
		BaseURL: cfg.RemoteConfig.BaseURL,
		Tokens: &auth.TokenSource{
			BaseURL:      cfg.Identity.BaseURL,
			ClientID:     cfg.Identity.ClientID,
			ClientSecret: cfg.Identity.ClientSecret,
		},
		Logger:    logger,
		UserAgent: "statehouse/" + version,
	}
	// Longer than a SIGHUP reload's budget: a timeout here exits, and right
	// after a host reboot identity and config may be up but slow.
	fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = remoteCfgFetcher.ApplyRemote(fetchCtx, &cfg)
	fetchCancel()
	if err != nil {
		logger.Error("remote config unavailable; refusing to start without it",
			"url", cfg.RemoteConfig.BaseURL, "error", err)
		os.Exit(1)
	}

	logger.Info("starting", "config", *configPath, "broker", cfg.MQTT.Broker, "http", cfg.HTTP.Listen)

	store := state.NewStore()
	engine := state.NewEngine(cfg, store, testutil.RealClock{})

	if cfg.RecentLog.MaxSizeMB != 0 {
		// The file now holds only the in-memory window (#108); the byte cap
		// is accepted so existing configs load, but has no effect.
		logger.Warn("recent_log.max_size_mb is ignored: the log keeps the newest events it serves; remove the key",
			"max_size_mb", cfg.RecentLog.MaxSizeMB)
	}
	hlog, err := history.Open(cfg.RecentLog.Path, cfg.RecentLog.RetentionHours, recentLogEntries)
	if err != nil {
		logger.Warn("recent log open failed; continuing without disk persistence", "error", err)
		hlog, _ = history.Open("", cfg.RecentLog.RetentionHours, recentLogEntries)
	}
	histSink := &history.Sink{Log: hlog, Logger: logger}
	engine.AddCanonicalSink(histSink)
	engine.AddDerivedSink(histSink)

	mqttClient := mqtt.New(mqtt.Config{
		Broker:   cfg.MQTT.Broker,
		ClientID: cfg.MQTT.ClientID,
		Username: cfg.MQTT.Username,
		Password: cfg.MQTT.Password,
	})
	if err := mqttClient.Connect(); err != nil {
		logger.Warn("mqtt connect failed; will retry in background", "error", err)
	}

	// Seed each device's last reading from statehouse's own retained
	// messages before a restart (#111). Subscribed before the adapters, so
	// it is there before devices are discovered; the engine keeps a seed for
	// a device not discovered yet, applies it to quiet sensors with no
	// reading, and lets the first real reading replace it.
	seed := httpapi.SeedHandler(cfg.MQTT.PublishPrefix, func(id string, l model.Latest) bool {
		ok := engine.RestoreLatest(id, l)
		logger.Debug("seeded last reading from retained message", "device", id, "last_seen", l.LastSeen, "applied_now", ok)
		return ok
	})
	if err := mqttClient.Subscribe(cfg.MQTT.PublishPrefix+"/state/devices/+", 0, seed); err != nil {
		logger.Warn("mqtt subscribe failed", "topic", cfg.MQTT.PublishPrefix+"/state/devices/+", "error", err)
	}

	// Adapter registry. Each adapter knows its protocol's quirks and
	// translates them into engine calls; the engine itself knows
	// nothing about Z2M, Tasmota, Shelly, etc. To add a new source,
	// add an adapter and append it here.
	var adapters []adapter.Adapter
	if cfg.Adapters.Zigbee2MQTT.IsEnabled() {
		adapters = append(adapters, zigbee2mqtt.New(engine, cfg.Adapters.Zigbee2MQTT.BaseTopic, logger))
	}
	if cfg.Adapters.Boiler.IsEnabled() {
		adapters = append(adapters, boiler.New(engine, cfg.Adapters.Boiler.BaseTopic, logger))
	}
	if cfg.Adapters.UPS.IsEnabled() {
		adapters = append(adapters, ups.New(engine, cfg.Adapters.UPS.BaseTopic, logger))
	}
	if cfg.Adapters.Climate.IsEnabled() {
		adapters = append(adapters, climate.New(engine, cfg.Adapters.Climate.BaseTopic, logger))
	}
	if cfg.Adapters.Meter.IsEnabled() {
		adapters = append(adapters, meter.New(engine, cfg.Adapters.Meter.BaseTopic, logger))
	}
	if cfg.Adapters.Intercom.IsEnabled() {
		adapters = append(adapters, intercom.New(engine, cfg.Adapters.Intercom.BaseTopic, logger))
	}
	if cfg.Adapters.Tanktemp.IsEnabled() {
		adapters = append(adapters, tanktemp.New(engine, cfg.Adapters.Tanktemp.BaseTopic, logger))
	}
	if cfg.Adapters.Washhouse.IsEnabled() {
		adapters = append(adapters, washhouse.New(engine, cfg.Adapters.Washhouse.BaseTopic, logger))
	}
	for _, a := range adapters {
		for _, filter := range a.Subscriptions() {
			if err := mqttClient.Subscribe(filter, adapter.QoSFor(a, filter), a.HandleMessage); err != nil {
				logger.Warn("mqtt subscribe failed", "adapter", a.Name(), "topic", filter, "error", err)
			}
		}
		logger.Info("adapter ready", "name", a.Name(), "subscriptions", a.Subscriptions())
	}

	// Look up per-class staleness override for DTO building.
	stalenessFor := func(class string) *int {
		if c, ok := cfg.DeviceClasses[class]; ok {
			return c.StalenessSeconds
		}
		return nil
	}
	publisher := &mqtt.Publisher{
		Client: mqttClient,
		Prefix: cfg.MQTT.PublishPrefix,
		Store:  store,
		Logger: logger,
		BuildSnapshot: func(snap model.Snapshot, now time.Time) any {
			return httpapi.BuildSnapshot(snap, store.ActiveSignals(now), store.RecentActivity(state.ActivityLogSize), now, stalenessFor, time.Time{}, cfg.Site.ID)
		},
		BuildHouse: func(h model.House, now time.Time) any {
			return httpapi.BuildHouseResponse(h, now)
		},
		BuildDevice: func(d model.Device, now time.Time) any {
			return httpapi.BuildDeviceResponse(d, now, stalenessFor(d.Class))
		},
	}
	// Start the bounded-queue worker before wiring the publisher as a
	// sink so the first inbound MQTT message can't take the
	// synchronous fallback path (issue #50).
	publisher.Start()
	engine.AddDerivedSink(publisher)

	influxWriter := influx.New(cfg.Influx.Enabled, influx.Config{
		URL:    cfg.Influx.URL,
		Org:    cfg.Influx.Org,
		Bucket: cfg.Influx.Bucket,
		Token:  cfg.Influx.Token,
	}, store, logger)
	influxWriter.Site = cfg.Site.ID
	engine.AddCanonicalSink(influxWriter)
	engine.AddDerivedSink(influxWriter)

	api := httpapi.New(cfg.HTTP.Listen, store, hlog, mqttClient, influxWriter, logger, cfg.DeviceClasses)
	api.Version = version
	api.Site = cfg.Site.ID
	api.Publisher = publisher
	api.RemoteConfig = remoteCfgFetcher
	api.IdentityURL = cfg.Identity.BaseURL
	api.ServiceTokens = httpapi.ServiceTokenPolicyFromConfig(cfg.Auth.ServiceTokens)
	// State the inbound auth posture at startup. Which principals can read
	// house state is not something an operator should have to infer from the
	// absence of a config block.
	if cfg.Identity.BaseURL == "" {
		logger.Warn("inbound authentication is DISABLED: identity.base_url is not set, " +
			"so every endpoint is readable without a token")
	} else {
		st := cfg.Auth.ServiceTokens
		logger.Info("inbound authentication enabled",
			"issuer", cfg.Identity.BaseURL,
			"service_tokens", st.IsEnabled(),
			"required_audience", st.RequiredAudience,
			"required_scope", st.RequiredScope,
			"allowed_clients", st.AllowedClients)
	}
	api.PublicURL = cfg.HTTP.PublicURL
	api.AllowedOrigins = cfg.HTTP.AllowedOrigins
	engine.AddCanonicalSink(api)
	engine.AddDerivedSink(api)

	// Wire rich intercom events to the API sink now that api is available.
	for _, a := range adapters {
		if ic, ok := a.(*intercom.Adapter); ok {
			ic.SetDerivedSink(api)
		}
	}

	go watchSIGHUP(baseCfg, remoteCfgFetcher, engine, logger)

	ctx, cancel := signalContext()
	defer cancel()

	// Tick: drives the availability debounce + house recompute.
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				engine.Tick()
			}
		}
	}()

	// Periodic snapshot publication.
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				publisher.PublishSnapshot()
			}
		}
	}()

	logger.Info("ready")
	if err := api.Start(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("http server", "error", err)
	}

	logger.Info("shutting down")
	publisher.Close()
	mqttClient.Disconnect()
	influxWriter.Close()
	if err := hlog.Close(); err != nil {
		logger.Warn("recent log close", "error", err)
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-ch
		cancel()
	}()
	return ctx, cancel
}

// watchSIGHUP listens for SIGHUP and re-applies remote config to the engine
// without restarting the process. On each signal it re-fetches all three
// namespaces onto a fresh copy of baseCfg (no stale remote values carry
// over), then calls engine.ReloadConfig with the result.
//
// If any namespace fails, the engine keeps the config it is running: the
// alternative is a section silently reset to its defaults, such as every
// device or adapter setting gone because the config service blipped. The
// local file is not re-read; changing it needs a restart.
//
// Adapters are built once at startup, so a reload changes their settings in
// the engine's config but does not start or stop one. That also needs a
// restart.
func watchSIGHUP(baseCfg config.Config, fetcher *config.Fetcher, eng *state.Engine, logger *slog.Logger) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	for range ch {
		logger.Info("SIGHUP: reloading remote config")
		newCfg := baseCfg
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := fetcher.ApplyRemote(ctx, &newCfg)
		cancel()
		if err != nil {
			logger.Error("SIGHUP: remote config reload failed; keeping the running config", "error", err)
			continue
		}
		eng.ReloadConfig(newCfg)
		logger.Info("SIGHUP: remote config reload complete")
	}
}
