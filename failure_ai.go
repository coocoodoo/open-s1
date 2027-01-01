package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"
)

// A trained eye on another computer. The printer itself is far too small for a neural network, but a
// PC, a NAS or a Raspberry Pi in the same network can run the one of the open source project Obico
// (its "ml_api"). It is asked with the address of a picture and answers with what looks like a
// failure and how sure it is:
//
//	GET <server>/p/?img=<address>   {"detections": [["failure", 0.46, [x, y, w, h]], ...]}
//
// Like messages to a phone, this only ever goes to an address on the own network.

const (
	failurePicturePath = "/opens1/vision/picture.jpg"
	aiAnswerWait       = 20 * time.Second
)

var aiClient = &http.Client{
	Timeout:       aiAnswerWait,
	Transport:     &http.Transport{DisableKeepAlives: true, DialContext: notifyDialer.DialContext},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// askFailureAI gives the sum of how sure the server is of everything it found in the picture.
func askFailureAI(server, picture string) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), aiAnswerWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/p/?img="+url.QueryEscape(picture), nil)
	if err != nil {
		return 0, err
	}
	resp, err := aiClient.Do(req)
	if err != nil {
		if errors.Is(err, errNotLocal) {
			return 0, errNotLocal
		}
		return 0, errors.New("the server does not answer")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Detections [][]json.RawMessage `json:"detections"`
		Message    string              `json:"message"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return 0, fmt.Errorf("the server answered with something else (%d)", resp.StatusCode)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return 0, errors.New("the server wants a token. Run it without ML_API_TOKEN")
	case resp.StatusCode != http.StatusOK:
		return 0, errors.New("the server could not load the printer's picture. It has to reach the printer on port 80")
	}
	sum := 0.0
	for _, d := range out.Detections {
		var sure float64
		if len(d) >= 2 && json.Unmarshal(d[1], &sure) == nil && sure > 0 && sure <= 1 {
			sum += sure
		}
	}
	return sum, nil
}

// aiMemory smooths the answers: a single picture is often misread, a failure stays.
type aiMemory struct {
	n           int
	short, long float64
}

const aiFirstLooks = 5 // before they count

// add takes an answer and gives a score from 0 to 100; 65 is a failure at this sensitivity.
func (m *aiMemory) add(p float64, sensitivity int) float64 {
	m.n++
	m.short += (p - m.short) * math.Max(2.0/7, 1/float64(m.n))
	above := m.short - m.long
	if m.n <= aiFirstLooks || above < 0.2 { // what this print always looks like
		m.long += (p - m.long) * math.Max(1.0/60, 1/float64(m.n))
	}
	if m.n <= aiFirstLooks {
		return 0
	}
	least := 0.75 - 0.0055*float64(sensitivity) // 0.42 at 60
	return clampF(above/least*65, 0, 100)
}

// failurePicture is the address under which the server on the other computer finds the picture.
func (s *OpenS1Server) failurePicture() (string, error) {
	ip := getLocalIP()
	if ip == "" {
		return "", errors.New("the printer is not on a network")
	}
	return fmt.Sprintf("http://%s%s?pass=%s&t=%d", ip, failurePicturePath, picturePass, time.Now().UnixMilli()), nil
}
