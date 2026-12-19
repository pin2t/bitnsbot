package core

import "time"

// SetPing sets the watchdog's interval. Call it before Init.
func SetPing(interval time.Duration) { pingInterval = interval }

// Current is the connection calls go through now.
func Current() any { return current.Load() }
