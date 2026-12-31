package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Pure-Go RFC 6455 WebSocket Hub for Moonraker /websocket JSON-RPC 2.0
// Zero external dependencies!

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

type WSClient struct {
	conn net.Conn
	br   *bufio.Reader
	out  chan wsFrame // written by one goroutine, so a sleeping laptop cannot hold up the others
	subs map[string]bool
	subM sync.RWMutex
}

type wsFrame struct {
	opcode  byte
	payload []byte
}

type WSHub struct {
	mu      sync.RWMutex
	clients map[*WSClient]bool
	server  *OpenS1Server
}

func NewWSHub(s *OpenS1Server) *WSHub {
	return &WSHub{
		clients: make(map[*WSClient]bool),
		server:  s,
	}
}

func (h *WSHub) count() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

func (h *WSHub) HandleUpgrade(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := conn.Write([]byte(resp)); err != nil {
		conn.Close()
		return
	}

	client := &WSClient{
		conn: conn,
		br:   rw.Reader,
		out:  make(chan wsFrame, 32),
		subs: make(map[string]bool),
	}
	h.mu.Lock()
	h.clients[client] = true
	h.mu.Unlock()
	stop := make(chan struct{})
	go client.writeLoop(stop)

	defer func() {
		h.mu.Lock()
		delete(h.clients, client)
		h.mu.Unlock()
		close(stop)
		conn.Close()
	}()

	for {
		opcode, payload, err := client.readFrame()
		if err != nil {
			return
		}
		switch opcode {
		case 0x8: // Close
			_ = client.send(0x8, nil)
			return
		case 0x9: // Ping
			_ = client.send(0xA, payload)
		case 0x1: // Text JSON-RPC (async so long G-code macros never block Emergency Stop / Ping)
			go h.handleRPC(client, payload)
		}
	}
}

func (c *WSClient) readFrame() (byte, []byte, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c.br, hdr); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)

	switch length {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext)
	}
	if length > 4*1024*1024 {
		return 0, nil, errors.New("frame too large")
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

func (c *WSClient) writeLoop(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case f := <-c.out:
			if err := c.writeFrame(f.opcode, f.payload); err != nil {
				c.conn.Close() // ends the read loop, which cleans up
				return
			}
		}
	}
}

// send queues a frame that must arrive. A client that does not take it in time is dropped.
func (c *WSClient) send(opcode byte, payload []byte) error {
	select {
	case c.out <- wsFrame{opcode, payload}:
		return nil
	case <-time.After(6 * time.Second):
		c.conn.Close()
		return errors.New("websocket client is not reading")
	}
}

// offer queues an update without waiting. A slow client misses it and gets the next one.
func (c *WSClient) offer(payload []byte) {
	select {
	case c.out <- wsFrame{0x1, payload}:
	default:
	}
}

func (c *WSClient) writeFrame(opcode byte, payload []byte) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	n := len(payload)
	if n < 126 {
		hdr = append(hdr, byte(n))
	} else if n < 65536 {
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	} else {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		hdr = append(hdr, 127)
		hdr = append(hdr, b[:]...)
	}
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := c.conn.Write(payload)
		return err
	}
	return nil
}

func (c *WSClient) SendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.send(0x1, b)
}

func (h *WSHub) BroadcastStatus(status map[string]any) {
	h.broadcast("notify_status_update", []any{status, float64(time.Now().UnixNano()) / 1e9})
}

func (h *WSHub) BroadcastGcodeResponse(line string) {
	h.broadcast("notify_gcode_response", []any{line})
}

// broadcast runs inside the status poll, so it must never wait for a client.
func (h *WSHub) broadcast(method string, params []any) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.clients) == 0 {
		return
	}
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return
	}
	for c := range h.clients {
		c.offer(b)
	}
}

func (h *WSHub) handleRPC(c *WSClient, payload []byte) {
	var req struct {
		JSONRPC string         `json:"jsonrpc"`
		Method  string         `json:"method"`
		Params  map[string]any `json:"params"`
		ID      any            `json:"id"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return
	}

	reply := func(res any, errMsg string) {
		if req.ID == nil {
			return
		}
		if errMsg != "" {
			_ = c.SendJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32000, "message": errMsg},
			})
			return
		}
		_ = c.SendJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  res,
		})
	}

	s := h.server
	switch req.Method {
	case "server.connection.identify":
		reply(map[string]any{"connection_id": time.Now().UnixNano() & 0x7fffffff}, "")
	case "server.info":
		reply(s.buildServerInfo(), "")
	case "server.config":
		reply(s.buildServerConfig(), "")
	case "server.temperature_store":
		reply(s.klipper.GetTempStore(), "")
	case "server.gcode_store":
		reply(map[string]any{"gcode_store": s.klipper.GetGcodeLog(100)}, "")
	case "server.webcams.list":
		reply(s.buildWebcamsList(), "")
	case "server.files.roots":
		reply(s.buildFileRoots(), "")
	case "server.database.list":
		reply(map[string]any{"namespaces": s.databaseNamespaces(), "backups": []string{}}, "")
	case "server.database.get_item":
		ns, _ := req.Params["namespace"].(string)
		key, _ := req.Params["key"].(string)
		item, err := s.databaseItem(ns, key)
		if err != nil {
			reply(nil, err.Error())
			break
		}
		reply(item, "")
	case "server.files.list":
		reply(s.listGcodeFiles(), "")
	case "printer.info":
		reply(s.buildPrinterInfo(), "")
	case "printer.objects.list":
		reply(map[string]any{"objects": s.klipper.GetObjects()}, "")
	case "printer.objects.query", "printer.objects.subscribe":
		if objs, ok := req.Params["objects"].(map[string]any); ok {
			c.subM.Lock()
			for k := range objs {
				c.subs[k] = true
			}
			c.subM.Unlock()
		}
		reply(map[string]any{
			"eventtime": float64(time.Now().UnixNano()) / 1e9,
			"status":    s.klipper.GetStatusSnapshot(),
		}, "")
	case "printer.gcode.script":
		script, _ := req.Params["script"].(string)
		if err := s.RunUserGcode(script); err != nil {
			reply(nil, err.Error())
		} else {
			reply("ok", "")
		}
	case "printer.print.start":
		fn, _ := req.Params["filename"].(string)
		if err := s.startPrintFile(fn); err != nil {
			reply(nil, err.Error())
		} else {
			reply("ok", "")
		}
	case "printer.print.pause":
		if err := s.klipper.RunGcode("PAUSE"); err != nil {
			reply(nil, err.Error())
		} else {
			reply("ok", "")
		}
	case "printer.print.resume":
		if err := s.klipper.RunGcode("RESUME"); err != nil {
			reply(nil, err.Error())
		} else {
			reply("ok", "")
		}
	case "printer.print.cancel":
		if err := s.cancelPrint(); err != nil {
			reply(nil, err.Error())
		} else {
			reply("ok", "")
		}
	case "printer.emergency_stop":
		if err := s.emergencyStop(); err != nil {
			reply(nil, err.Error())
		} else {
			reply("ok", "")
		}
	case "printer.restart", "printer.firmware_restart", "machine.reboot", "machine.shutdown":
		if why := s.printAtRisk(); why != "" {
			reply(nil, "this would stop the print: "+why)
			return
		}
		switch req.Method {
		case "machine.reboot":
			scheduleSystemCommand("reboot")
			reply("ok", "")
			return
		case "machine.shutdown":
			scheduleSystemCommand("poweroff")
			reply("ok", "")
			return
		}
		s.restartMotion()
		reply("ok", "")
	case "server.history.list":
		reply(s.history.moonrakerList(), "")
	case "server.history.totals":
		reply(s.history.moonrakerTotals(), "")
	case "machine.system_info":
		reply(s.buildSystemInfo(), "")
	case "machine.proc_stats":
		reply(s.buildProcStats(), "")
	default:
		log.Printf("[ws] unhandled method: %s", req.Method)
		reply(map[string]any{}, "")
	}
}
