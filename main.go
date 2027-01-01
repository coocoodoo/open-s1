// The printer has no web certificates of its own, or old ones: those built in are used.
//
//go:debug x509usefallbackroots=1
package main

import (
	"context"
	"embed"
	"flag"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const OpenS1Version = "1.5.2"

//go:embed web/*
var webFS embed.FS

type OpenS1Server struct {
	klipper     *KlipperClient
	ws          *WSHub
	camera      *CameraService
	ota         *OTAManager
	settings    *SettingsStore
	vision      *VisionService
	hms         *HMSService
	metaCache   *GcodeMetaCache
	gcodeDir    string
	printerCfg  string
	dataDir     string // where Open S1 keeps what must survive a restart
	startedAt   time.Time
	prep        printPrep
	preview     *PreviewService
	trim        zTrim
	cpu         cpuMeter
	resume      resumeOffer
	history     *HistoryService
	cal         *CalMemory
	slots       *slotMemory // what the user said is in the slots
	job         jobCal
	clock       jobClock
	notices     noticeBoard
	watch       watchState
	notify      *Notifier // messages to a phone
	pause       pauseWatch
	firstLayer  firstLayerWatch
	hubTold     hubTold
	spools      *spoolBook
	spoolCheck  spoolCheck
	pauses      *pausePlan
	auth        *webAuth
	layerCheck  layerCheck
	slack       slackWatch
	tune        tuneWatch
	engineMu    sync.Mutex
	engineReady time.Time                // when a wait for the engine last ended well; guarded by engineMu
	engine      engineSwitch             // which motion engine runs, see engine_switch.go
	touch       atomic.Pointer[TouchApp] // the touchscreen, when there is one
	ioBusy      atomic.Int32             // files that are on their way in: uploads, copies from the stick, updates
	idleHeat    idleHeat
	limits      testLimits
	web         webFront
	shot        screenShot
	// testMu: one test print is started at a time. A test is written and noted before its print
	// is asked for. Of two starts at the same moment, both found the printer free; the one that
	// lost replaced the file the other prints from and then took away the note its pads are
	// judged by.
	testMu    sync.Mutex
	importing atomic.Bool // a file is being copied from the USB drive
	wifiBusy  atomic.Bool // a change of network is being tried
	wifi      wifiState
	updates   *updateService
	extras    extraWatch   // light and air filter around a print
	queue     *printList   // what is printed next, and a print for later
	guide     unclogGuide  // the helper for a clogged nozzle
	lock      *screenLock  // the PIN of the touchscreen
	outside   *outsideDoor // the way in from outside the home network
}

func (s *OpenS1Server) registerAllRoutes(mux *http.ServeMux) {
	s.registerMoonrakerRoutes(mux)
	s.registerOpenS1Routes(mux)
	s.registerObjectsAndMeshRoutes(mux)
	s.registerTuneRoutes(mux)
	s.registerCalibrationAndACERoutes(mux)
	s.registerVisionRoutes(mux)
	s.registerHMSRoutes(mux)
	s.registerOTARoutes(mux)
	s.registerEngineRoutes(mux)
	s.registerPrintRoutes(mux)
	s.registerPreviewRoutes(mux)
	s.registerJobRoutes(mux)
	s.registerHostRoutes(mux)
	s.registerResumeRoutes(mux)
	s.registerSpoolRoutes(mux)
	s.registerPauseRoutes(mux)
	s.registerAuthRoutes(mux)
	s.registerBackupRoutes(mux)
	s.registerHistoryRoutes(mux)
	s.registerAutoCalibrationRoutes(mux)
	s.registerNoticeRoutes(mux)
	s.registerNotifyRoutes(mux)
	s.registerScreenRoutes(mux)
	s.registerUpdateRoutes(mux)
	s.registerQueueRoutes(mux)
	s.registerUnclogRoutes(mux)
	s.registerLockRoutes(mux)
	s.registerOutsideRoutes(mux)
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
	if runtime.GOOS == "linux" && restoreWifi(wpaConfigPath) {
		log.Printf("[wifi] a change of network was never finished: back on the one from before")
		go func() {
			// When the printer has just been switched on, start_opens1.sh is about to start
			// wpa_supplicant itself, with the file as it is again now.
			if supplicantAnswers() {
				wifiReconnect()
			}
		}()
	}
	InitTheme(*otaDir)
	saveInBackground = true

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
		dataDir:    *otaDir,
		startedAt:  time.Now(),
		notify:     NewNotifier(*otaDir),
	}
	srv.notify.camera = func() ([]byte, error) { return cam.CaptureSnapshot(snapshotWait) }
	srv.notices.onAdd = srv.notify.push
	srv.ws = NewWSHub(srv)
	srv.vision = NewVisionService(srv, *otaDir)
	srv.hms = NewHMSService(srv, *otaDir)
	srv.preview = NewPreviewService(srv, filepath.Join(filepath.Dir(filepath.Clean(*gcodeDir)), "opens1_preview"))

	srv.history = NewHistoryService(srv, *otaDir)
	srv.hms.fixCounts(srv.history)
	srv.cal = NewCalMemory(*otaDir)
	srv.slots = newSlotMemory(*otaDir)
	srv.spools = newSpoolBook(*otaDir)
	srv.pauses = newPausePlan(*otaDir)
	srv.auth = newWebAuth(*otaDir)
	srv.queue = newPrintList(*otaDir)
	srv.lock = newScreenLock(*otaDir)
	srv.outside = newOutsideDoor(srv, *otaDir)
	srv.klipper.onScriptDone = srv.noteMesh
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
	startLogCap(ctx)
	StartMDNS(ctx)
	ota.busy = func() bool { return !srv.idleForSure() }
	ota.MarkBootHealthy(func() error { return srv.selfCheck(*httpAddr) })
	srv.updates = newUpdateService(srv, *otaDir)
	srv.noteUpdate(*otaDir)
	go srv.updates.run(ctx)
	srv.tellScreenRestart()
	if runtime.GOOS == "linux" {
		go srv.watchEngine(5 * time.Second)
	}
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
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json")
	fileServer := http.FileServer(http.FS(subWeb))
	mux.Handle("/", fileServer)

	handler := corsMiddleware(srv.requirePassword(srv.noteUse(mux)))
	srv.web.setHandler(handler)
	srv.outside.handler = mux
	go srv.outside.run(ctx)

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
			ln, err := listenPatiently(addr, 15, 2*time.Second)
			if err != nil {
				log.Printf("[opens1] %s error on %s: %v", label, addr, err)
				return
			}
			log.Printf("[opens1] %s listening on %s", label, addr)
			if addr == *httpAddr {
				srv.web.open.Store(true)
			}
			if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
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
	setBacklight(100) // whatever comes next must be seen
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
