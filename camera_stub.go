//go:build !linux

package main

import (
	"context"
	"errors"
	"net/http"
	"time"
)

type CameraService struct{}

func NewCameraService() *CameraService { return &CameraService{} }

func (c *CameraService) Start(ctx context.Context) {}

func (c *CameraService) CaptureSnapshot(timeout time.Duration) ([]byte, error) {
	return nil, errors.New("camera unavailable on non-linux")
}

func (c *CameraService) Status() map[string]any {
	return map[string]any{
		"active":   false,
		"device":   "stub",
		"card":     "Non-Linux Test Stub",
		"error":    "V4L2 camera active only on Linux (RV1106)",
		"cloud":    false,
		"protocol": "Local V4L2 MJPEG (No Agora SDK)",
	}
}

func (c *CameraService) HandleHTTP(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "V4L2 camera only available on Kobra S1 Linux hardware", http.StatusServiceUnavailable)
}
