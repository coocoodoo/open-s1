package main

import (
	"regexp"
	"strings"
	"testing"
)

// Controls the page has had from the start. A redesign may move them, not drop them.
var webControls = []string{
	`aceAction('cut',0)`,
	`aceAction('feed',0)`,
	`aceAction('feed',1)`,
	`aceAction('feed',2)`,
	`aceAction('feed',3)`,
	`aceAction('unwind_all',0)`,
	`aceDry('start',45,240)`,
	`aceDry('start',55,240)`,
	`aceDry('stop',0,0)`,
	`apiPost('/opens1/beep')`,
	`clearConsole()`,
	`confirmCancel()`,
	`confirmReboot()`,
	`confirmRestoreStock()`,
	`connectWifi()`,
	`saveNotify(false)`,
	`saveNotify(true)`,
	`openNotifyHelp()`,
	`newWebhookId()`,
	`acceptOwnCert()`,
	`showNotifyService()`,
	`copyOrcaHost()`,
	`emergencyStop()`,
	`extrude(-25)`,
	`extrude(-5)`,
	`extrude(25)`,
	`extrude(5)`,
	`handleConsoleKey(event)`,
	`handleFileSelect(this.files)`,
	`jog('X', -1)`,
	`jog('X', 1)`,
	`jog('Y', -1)`,
	`jog('Y', 1)`,
	`jog('Z', -1)`,
	`jog('Z', 1)`,
	`loadCalibration()`,
	`loadConfig()`,
	`loadFiles()`,
	`loadHMS()`,
	`loadOTA()`,
	`loadObjects()`,
	`loadPrivacy()`,
	`loadTimelapses()`,
	`pickFile(false)`,
	`pickFile(true)`,
	`pickOTA('binary')`,
	`pickOTA('bundle')`,
	`resetSpaghetti()`,
	`rollbackOTA()`,
	`runAdaptiveMesh(false)`,
	`runCal('auto_zoffset', false)`,
	`runCal('fix_06mm_pa')`,
	`openFlowCal()`, `startFlowCal()`, `pickFlowMaterial()`, `confirmNotice(false)`, `confirmNotice(true)`,
	`runCal('input_shaper', true)`,
	`runCal('pid_bed', true)`,
	`runCal('pid_nozzle', true)`,
	`runSelectedMeshGrid()`,
	`runSpaghettiScan()`,
	`saveAceConfig()`,
	`saveConfig()`,
	`savePrintOptions()`,
	`saveVisionSettings()`,
	`scanWifi()`,
	`selectMeshGrid(5)`,
	`selectMeshGrid(6)`,
	`selectMeshGrid(7)`,
	`selectMeshGrid(8)`,
	`selectMeshGrid(9)`,
	`sendGcode('BED_MESH_OUTPUT')`,
	`sendGcode('G28 X Y')`,
	`sendGcode('G28 X')`,
	`sendGcode('G28 Y')`,
	`sendGcode('G28 Z')`,
	`sendGcode('G28')`,
	`sendGcode('HELP')`,
	`sendGcode('M105')`,
	`sendGcode('M115')`,
	`sendGcode('M84')`,
	`sendGcode('QUERY_ENDSTOPS')`,
	`sendGcode('SAVE_CONFIG')`,
	`sendGcode('STATUS')`,
	`sendGcode('TURN_OFF_HEATERS')`,
	`sendGcode('WIPE_ENTER\nWIPE_NOZZLE\nWIPE_EXIT')`,
	`setAdaptiveMesh(this.checked)`,
	`setBed()`,
	`setBed(0)`,
	`setBed(100)`,
	`setBed(60)`,
	`setBed(80)`,
	`setFan(0, this.value)`,
	`setFan(2, this.value)`,
	`setFan(3, this.value)`,
	`setFlow(this.value)`,
	`setLivePA(this.value)`,
	`setNozzle()`,
	`setNozzle(0)`,
	`setNozzle(210)`,
	`setNozzle(240)`,
	`setNozzle(260)`,
	`setNozzleSize(0.25)`,
	`setNozzleSize(0.4)`,
	`setNozzleSize(0.6)`,
	`setNozzleSize(0.8)`,
	`setSpeed(this.value)`,
	`saveAutoOptions()`, `skipCalibration()`, `startPadTest('flow')`, `startPadTest('layer')`, `dropPadTest('flow')`, `dropPadTest('layer')`, `renderCalChoice(dialogCheck)`,
	`answerResume(true)`, `answerResume(false)`, `showFilesView('history')`, `clearHistory()`, `clearPreviews()`, `togglePlayer()`, `restartFirmware()`,
	`setSpeedMode('ludicrous')`,
	`setSpeedMode('silent')`,
	`setSpeedMode('sport')`,
	`setSpeedMode('standard')`,
	`setStep(0.1, this)`,
	`setStep(1, this)`,
	`setStep(10, this)`,
	`setStep(50, this)`,
	`submitConsole()`,
	`takeTimelapseSnap()`,
	`toggleCam()`,
	`toggleLED()`,
	`toggleTheme()`,
	`uploadOTAFile(this.files)`,
	`addPause()`,
	`addDialogPause()`,
	`setAccess(false)`,
	`setAccess(true)`,
	`logout()`,
	`saveBackup()`,
	`restoreBackup(this)`,
	`saveFailureAI()`,
	`zAdjust(-0.01)`,
	`zAdjust(-0.05)`,
	`zAdjust(0.01)`,
	`zAdjust(0.05)`,
	`jobAction('/printer/print/pause','Pausing')`,
	`jobAction('/printer/print/resume','Resuming')`,
	`openLater()`, `addToQueue()`, `planLater()`, `openUnclog()`, `startUnclog()`, `stopUnclog()`,
	`saveExtras()`, `setPIN()`, `dropPIN()`, `lockScreen()`, `openDoor()`, `closeDoor()`, `forgetDoor()`, `saveDoorServer()`,
}

func webSource(t *testing.T, name string) string {
	t.Helper()
	b, err := webFS.ReadFile("web/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWebPageKeepsEveryControlAndHasNoLooseEnds(t *testing.T) {
	page := webSource(t, "index.html")
	js := webSource(t, "viewer3d.js") + "\n" + webSource(t, "app.js") + "\n" + webSource(t, "access.js") + "\n" + webSource(t, "device.js") + "\n" + webSource(t, "library.js") + "\n" + webSource(t, "more.js") + "\n" + webSource(t, "calibrate.js")

	for _, c := range webControls {
		if !strings.Contains(page, `"`+c+`"`) {
			t.Errorf("control is gone: %s", c)
		}
	}

	// Two functions with one name: the later one silently replaces the first.
	defined := map[string]bool{"document": true, "window": true}
	for _, m := range regexp.MustCompile(`(?m)^(?:async )?function (\w+)|^(?:const|let|var|class) (\w+)`).FindAllStringSubmatch(js, -1) {
		name := m[1] + m[2]
		if defined[name] {
			t.Errorf("%s is defined twice", name)
		}
		defined[name] = true
	}
	for _, m := range regexp.MustCompile(`on(?:click|change|input|keydown)="([A-Za-z_]\w*)[.(]`).FindAllStringSubmatch(page+js, -1) {
		if !defined[m[1]] {
			t.Errorf("a control calls %s, which does not exist", m[1])
		}
	}

	ids := map[string]int{}
	for _, m := range regexp.MustCompile(`\bid="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		if ids[m[1]]++; ids[m[1]] == 2 {
			t.Errorf("id %s is used twice", m[1])
		}
	}
	optional := map[string]bool{"railExtBar": true, "railBedBar": true, "railOrca": true} // checked before use
	for _, m := range regexp.MustCompile(`(?:getElementById|\$)\('([\w-]+)'\)`).FindAllStringSubmatch(js+page, -1) {
		if ids[m[1]] == 0 && !optional[m[1]] {
			t.Errorf("the script looks for #%s, which is not on the page", m[1])
		}
	}
	if strings.Contains(page, "https://") || strings.Contains(js, "https://") {
		t.Error("the page must work without internet")
	}
}
