package main

import (
	"fmt"
	"time"
)

const (
	inventoryTick           = 60 * time.Second
	inventoryStartDelay     = 10 * time.Second
	servicesReportInterval  = 10 * time.Minute
	storageReportInterval   = 10 * time.Minute
	unavailableRecheckEvery = 10 * time.Minute
)

type inventoryConfig struct {
	containers bool
	services   bool
	packages   bool
	hardware   bool
	storage    bool
	security   bool
	gpus       *gpuCollector 
}

type inventoryPayload struct {
	Containers *containersSection `json:"containers,omitempty"`
	Services   *servicesSection   `json:"services,omitempty"`
	Packages   *packagesSection   `json:"packages,omitempty"`
	Hardware   *hardwareSection   `json:"hardware,omitempty"`
	Storage    *storageSection    `json:"storage,omitempty"`
	Security   *securitySection   `json:"security,omitempty"`
}

func runInventory(stop <-chan struct{}, cfg inventoryConfig) {
	if !cfg.containers && !cfg.services && !cfg.packages && !cfg.hardware && !cfg.storage && !cfg.security {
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
	var containerNet containerNetTracker
	var hwNet netSampler
	if cfg.hardware {
		hwNet.sample() 
	}
	var lastStorage, lastSecurity time.Time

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
				sec := collectContainers(&containerNet)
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

		if cfg.hardware && cfg.gpus != nil {
			sec := collectHardware(cfg.gpus, &hwNet)
			payload.Hardware = &sec
		}

		sentStorage := false
		if cfg.storage && (lastStorage.IsZero() || time.Since(lastStorage) >= storageReportInterval) {
			sec := collectStorage()
			payload.Storage = &sec
			sentStorage = true
		}

		sentSecurity := false
		if cfg.security && (lastSecurity.IsZero() || time.Since(lastSecurity) >= storageReportInterval) {
			sec := collectSecurity()
			payload.Security = &sec
			sentSecurity = true
		}

		if payload.Containers != nil || payload.Services != nil || payload.Packages != nil || payload.Hardware != nil || payload.Storage != nil || payload.Security != nil {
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
				if sentStorage {
					lastStorage = time.Now()
				}
				if sentSecurity {
					lastSecurity = time.Now()
				}
			case status == 404:
				log("this Layeredy instance does not accept inventory reports yet; containers/services/updates reporting disabled")
				return
			case status == 429:
			case status == 400 && payload.Containers == nil && payload.Services == nil && payload.Packages == nil:
			default:
				log(fmt.Sprintf("inventory: unexpected response %d: %s", status, snippet(body)))
			}
		}

		timer.Reset(inventoryTick)
	}
}
