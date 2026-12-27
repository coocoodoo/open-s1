package main

import (
	"context"
	"embed"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const OpenS1Version = "1.0"

//go:embed web/*
var webFS embed.FS

type OpenS1Server struct {
	klipper    *KlipperClient
	ws         *WSHub
	camera     *CameraService
	ota        *OTAManager
	settings   *SettingsStore
	vision     *VisionService
	hms        *HMSService
	metaCache  *GcodeMetaCache
	gcodeDir   string
	printerCfg string
	startedAt  time.Time
	prep       printPrep
	preview    *PreviewService
	trim       zTrim
	cpu        cpuMeter
	resume     resumeOffer
	history    *HistoryService
}

func (s *OpenS1Server) registerAllRoutes(mux *http.ServeMux) {
	s.registerMoonrakerRoutes(mux)
	s.registerOpenS1Routes(mux)
	s.registerObjectsAndMeshRoutes(mux)
	s.registerCalibrationAndACERoutes(mux)
	s.registerVisionRoutes(mux)
	s.registerHMSRoutes(mux)
	s.registerOTARoutes(mux)
	s.registerPrintRoutes(mux)
	s.registerPreviewRoutes(mux)
	s.registerJobRoutes(mux)
	s.registerHostRoutes(mux)
	s.registerResumeRoutes(mux)
	s.registerHistoryRoutes(mux)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == bakeCommand {
		os.Exit(RunBakeCommand(os.Args[2:]))
	}
	klipperAddr := flag.String("klipper", "/tmp/unix_uds1", "Path to gklib Unix socket or tcp://host:port")
	gcodeDir := flag.String("gcodes", "/useremain/app/gk/gcodes", "G-code storage directory")
	printerCfg := flag.String("config", "/userdata/app/gk/printer.cfg", "Path to printer.cfg")
	otaDir := flag.String("ota-dir", "/userdata/opens1", "OpenS1 installation & Wi-Fi OTA directory")
	httpAddr := flag.String("http", ":80", "Primary Web UI + API listen address")
	moonrakerAddr := flag.String("moonraker", ":7125", "Moonraker/OrcaSlicer API listen address")
	noFB := flag.Bool("no-fb", false, "Disable Linux framebuffer status screen")
	allowOrigins := flag.String("allow-origins", "", "Extra web origins allowed to control the printer (comma separated)")
	flag.Parse()
	setAllowedOrigins(*allowOrigins)

	_ = os.MkdirAll(*gcodeDir, 0755)
	InitTheme(*otaDir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var splash *BootSplash
	if !*noFB {
		splash = StartBootSplash(ctx)
	}

	kc := NewKlipperClient(*klipperAddr)
	cam := NewCameraService()
	ota := NewOTAManager(*otaDir)
	settings := NewSettingsStore(*otaDir)
	srv := &OpenS1Server{
		klipper:    kc,
		camera:     cam,
		ota:        ota,
		settings:   settings,
		metaCache:  NewGcodeMetaCache(),
		gcodeDir:   *gcodeDir,
		printerCfg: *printerCfg,
		startedAt:  time.Now(),
	}
	srv.ws = NewWSHub(srv)
	srv.vision = NewVisionService(srv, *otaDir)
	srv.hms = NewHMSService(srv, *otaDir)
	srv.preview = NewPreviewService(srv, filepath.Join(filepath.Dir(filepath.Clean(*gcodeDir)), "opens1_preview"))

	srv.history = NewHistoryService(srv, *otaDir)
	srv.vision.repairInterrupted()
	removeStaleUploads(*gcodeDir)

	kc.onStatusUpdate = func(st map[string]any) {
		srv.ws.BroadcastStatus(st)
	}
	kc.onGcodeOutput = func(line string) {
		srv.ws.BroadcastGcodeResponse(line)
	}

	kc.Start(ctx)
	cam.Start(ctx)
	srv.vision.Start(ctx)
	srv.hms.Start(ctx)
	srv.preview.Start(ctx)
	srv.preview.Notify()
	srv.startJobTicker(ctx.Done())
	StartMDNS(ctx)
	ota.MarkBootHealthy()
	if !*noFB {
		StartFramebufferUI(ctx, srv, splash)
	}

	mux := http.NewServeMux()
	srv.registerAllRoutes(mux)

	subIcons, err := fs.Sub(uiAssetsFS, "assets/icons")
	if err == nil {
		mux.Handle("/icons/", http.StripPrefix("/icons/", http.FileServer(http.FS(subIcons))))
	}
	subWeb, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("embedded web fs error: %v", err)
	}
	fileServer := http.FileServer(http.FS(subWeb))
	mux.Handle("/", fileServer)

	handler := corsMiddleware(mux)

	startHTTP := func(addr string, label string) *http.Server {
		if addr == "" {
			return nil
		}
		hs := &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 15 * time.Second,
		}
		go func() {
			log.Printf("[opens1] %s listening on %s", label, addr)
			if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("[opens1] %s error on %s: %v", label, addr, err)
			}
		}()
		return hs
	}

	s1 := startHTTP(*httpAddr, "Web UI + API")
	var s2 *http.Server
	if *moonrakerAddr != "" && *moonrakerAddr != *httpAddr {
		s2 = startHTTP(*moonrakerAddr, "Moonraker / OrcaSlicer API")
	}

	log.Printf("[opens1] OpenS1 v%s started — 100%% Local, Zero Cloud, OrcaSlicer Ready", OpenS1Version)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	log.Printf("[opens1] shutting down...")
	cancel()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if s1 != nil {
		_ = s1.Shutdown(shutCtx)
	}
	if s2 != nil {
		_ = s2.Shutdown(shutCtx)
	}
}
