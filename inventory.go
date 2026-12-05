package main

import (
	"fmt"
	"time"
)


const (
	inventoryTick           = 60 * time.Second
	inventoryStartDelay     = 10 * time.Second
	servicesReportInterval  = 10 * time.Minute
	unavailableRecheckEvery = 10 * time.Minute
)

type inventoryConfig struct {
	containers bool
	services   bool
	packages   bool
}

type inventoryPayload struct {
	Containers *containersSection `json:"containers,omitempty"`
	Services   *servicesSection   `json:"services,omitempty"`
	Packages   *packagesSection   `json:"packages,omitempty"`
}

func runInventory(stop <-chan struct{}, cfg inventoryConfig) {
	if !cfg.containers && !cfg.services && !cfg.packages {
		return
	}

	var tracker *serviceTracker
	servicesUnavailableSent := false
	if cfg.services {
		if systemdAvailable() {
			tracker = newServiceTracker(servicesReportInterval)
		}
	}

	var pkgWatch *packageWatcher
	if cfg.packages {
		pkgWatch = &packageWatcher{manager: detectPackageManager()}
	}

	var lastContainersUnavailable time.Time

	timer := time.NewTimer(inventoryStartDelay)
	defer timer.Stop()

	for {
		select {
		case <-stop:
			return
		case <-timer.C:
		}

		payload := inventoryPayload{}
		sentServices, sentPackages := false, false

		if cfg.containers {
			if lastContainersUnavailable.IsZero() || time.Since(lastContainersUnavailable) >= unavailableRecheckEvery {
				sec := collectContainers()
				payload.Containers = &sec
				if !sec.Available {
					lastContainersUnavailable = time.Now()
				} else {
					lastContainersUnavailable = time.Time{}
				}
			}
		}

		if cfg.services {
			if tracker == nil {
				if !servicesUnavailableSent {
					payload.Services = &servicesSection{Available: false, Error: "systemd not detected", IntervalSeconds: int(servicesReportInterval / time.Second)}
					sentServices = true
				}
			} else if tracker.sample() {
				sec := tracker.section()
				payload.Services = &sec
				sentServices = true
			}
		}

		if pkgWatch != nil && pkgWatch.due() {
			sec := collectPackages(pkgWatch.manager)
			payload.Packages = &sec
			sentPackages = true
		}

		if payload.Containers != nil || payload.Services != nil || payload.Packages != nil {
			status, body, err := postJSON(inventoryURL, payload)
			switch {
			case err != nil:
				log(fmt.Sprintf("inventory report failed: %s (lyrdy.co/server-agent-error)", err.Error()))
			case status == 200:
				if sentServices {
					if tracker != nil {
						tracker.markReported()
					} else {
						servicesUnavailableSent = true
					}
				}
				if sentPackages {
					pkgWatch.markDone()
				}
			case status == 404:
				log("this Layeredy instance does not accept inventory reports yet; containers/services/updates reporting disabled")
				return
			case status == 429:
			default:
				log(fmt.Sprintf("inventory: unexpected response %d: %s", status, snippet(body)))
			}
		}

		timer.Reset(inventoryTick)
	}
}
