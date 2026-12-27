//go:build !linux

package main

import "context"

func StartBootSplash(ctx context.Context) *BootSplash { return nil }

func StartFramebufferUI(ctx context.Context, s *OpenS1Server, splash *BootSplash) {}
