package metrics

import (
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	maxCPUAlertingThresholdPCT  = 85
	maxRAMAlertingThresholdPCT  = 85
	maxDiskAlertingThresholdPCT = 90
)

var errorResetDuration = time.Minute * 5

const alertingError = "The %s utilization of %f%% could cause problems with video generation and delivery. Visit the documentation at http://owncast.online/docs/troubleshooting/ if you are experiencing issues."

func (s *Service) handleAlerting() {
	s.handleCPUAlerting()
	s.handleRAMAlerting()
	s.handleDiskAlerting()
}

func (s *Service) handleCPUAlerting() {
	if len(s.metrics.CPUUtilizations) < 2 {
		return
	}

	avg := recentAverage(s.metrics.CPUUtilizations)
	if avg > maxCPUAlertingThresholdPCT && s.inCPUAlertingState.CompareAndSwap(false, true) {
		log.Warnf(alertingError, "CPU", avg)
		s.scheduleAlertReset(&s.inCPUAlertingState)
	}
}

func (s *Service) handleRAMAlerting() {
	if len(s.metrics.RAMUtilizations) < 2 {
		return
	}

	avg := recentAverage(s.metrics.RAMUtilizations)
	if avg > maxRAMAlertingThresholdPCT && s.inRAMAlertingState.CompareAndSwap(false, true) {
		log.Warnf(alertingError, "memory", avg)
		s.scheduleAlertReset(&s.inRAMAlertingState)
	}
}

func (s *Service) handleDiskAlerting() {
	if len(s.metrics.DiskUtilizations) < 2 {
		return
	}

	avg := recentAverage(s.metrics.DiskUtilizations)
	if avg > maxDiskAlertingThresholdPCT && s.inDiskAlertingState.CompareAndSwap(false, true) {
		log.Warnf(alertingError, "disk", avg)
		s.scheduleAlertReset(&s.inDiskAlertingState)
	}
}

func (s *Service) scheduleAlertReset(flag *atomic.Bool) {
	resetTimer := time.NewTimer(errorResetDuration)
	go func() {
		defer resetTimer.Stop()
		select {
		case <-resetTimer.C:
			flag.Store(false)
		case <-s.stopCh:
		}
	}()
}

func recentAverage(values []TimestampedValue) float64 {
	return (values[len(values)-1].Value + values[len(values)-2].Value) / 2
}
