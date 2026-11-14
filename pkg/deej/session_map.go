package deej

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lxn/win"
	"github.com/omriharel/deej/pkg/deej/util"
	"github.com/thoas/go-funk"
	"go.uber.org/zap"
)

type sessionMap struct {
	deej   *Deej
	logger *zap.SugaredLogger

	m    map[string][]Session
	lock sync.Locker

	sessionFinder SessionFinder

	lastSessionRefresh   time.Time
	unmappedSessions     []Session
	lockedCurrentSliders map[int]time.Time
	lastCurrentTargets   []string
	currentTargetKey     string

	currentWindow win.HWND
}

const (
	masterSessionName = "master" // master device volume
	systemSessionName = "system" // system sounds volume
	inputSessionName  = "mic"    // microphone input level

	// some targets need to be transformed before their correct audio sessions can be accessed.
	// this prefix identifies those targets to ensure they don't contradict with another similarly-named process
	specialTargetTransformPrefix = "deej."

	// targets the currently active window (Windows-only, experimental)
	specialTargetCurrentWindow = "current"

	// targets all currently unmapped sessions (experimental)
	specialTargetAllUnmapped = "unmapped"

	// this threshold constant assumes that re-acquiring all sessions is a kind of expensive operation,
	// and needs to be limited in some manner. this value was previously user-configurable through a config
	// key "process_refresh_frequency", but exposing this type of implementation detail seems wrong now
	minTimeBetweenSessionRefreshes = time.Second * 5

	// determines whether the map should be refreshed when a slider moves.
	// this is a bit greedy but allows us to ensure sessions are always re-acquired, which is
	// especially important for process groups (because you can have one ongoing session
	// always preventing lookup of other processes bound to its slider, which forces the user
	// to manually refresh sessions). a cleaner way to do this down the line is by registering to notifications
	// whenever a new session is added, but that's too hard to justify for how easy this solution is
	maxTimeBetweenSessionRefreshes = time.Second * 45
	currentSliderLockTimeout       = time.Second * 3
)

// this matches friendly device names (on Windows), e.g. "Headphones (Realtek Audio)"
var deviceSessionKeyPattern = regexp.MustCompile(`^.+ \(.+\)$`)

func newSessionMap(deej *Deej, logger *zap.SugaredLogger, sessionFinder SessionFinder) (*sessionMap, error) {
	logger = logger.Named("sessions")

	m := &sessionMap{
		deej:                 deej,
		logger:               logger,
		m:                    make(map[string][]Session),
		lockedCurrentSliders: make(map[int]time.Time),
		lastCurrentTargets:   []string{},
		currentTargetKey:     "",
		lock:                 &sync.Mutex{},
		sessionFinder:        sessionFinder,
	}

	logger.Debug("Created session map instance")

	return m, nil
}

func (m *sessionMap) initialize() error {
	if err := m.getAndAddSessions(); err != nil {
		m.logger.Warnw("Failed to get all sessions during session map initialization", "error", err)
		return fmt.Errorf("get all sessions during init: %w", err)
	}

	m.setupOnConfigReload()
	m.setupOnSliderMove()

	return nil
}

func (m *sessionMap) release() error {
	if err := m.sessionFinder.Release(); err != nil {
		m.logger.Warnw("Failed to release session finder during session map release", "error", err)
		return fmt.Errorf("release session finder during release: %w", err)
	}

	return nil
}

// assumes the session map is clean!
// only call on a new session map or as part of refreshSessions which calls reset
func (m *sessionMap) getAndAddSessions() error {

	// mark that we're refreshing before anything else
	m.lastSessionRefresh = time.Now()
	m.unmappedSessions = nil

	sessions, err := m.sessionFinder.GetAllSessions()
	if err != nil {
		m.logger.Warnw("Failed to get sessions from session finder", "error", err)
		return fmt.Errorf("get sessions from SessionFinder: %w", err)
	}

	for _, session := range sessions {
		m.add(session)

		if !m.sessionMapped(session) {
			m.logger.Debugw("Tracking unmapped session", "session", session)
			m.unmappedSessions = append(m.unmappedSessions, session)
		}
	}

	m.logger.Infow("Got all audio sessions successfully", "sessionMap", m)

	return nil
}

func (m *sessionMap) setupOnConfigReload() {
	configReloadedChannel := m.deej.config.SubscribeToChanges()

	go func() {
		for {
			select {
			case <-configReloadedChannel:
				m.logger.Info("Detected config reload, attempting to re-acquire all audio sessions")
				m.refreshSessions(false)
			}
		}
	}()
}

func (m *sessionMap) setupOnSliderMove() {
	sliderEventsChannel := m.deej.serial.SubscribeToSliderMoveEvents()

	go func() {
		for {
			select {
			case event := <-sliderEventsChannel:
				m.handleSliderMoveEvent(event)
			}
		}
	}()
}

// performance: explain why force == true at every such use to avoid unintended forced refresh spams
func (m *sessionMap) refreshSessions(force bool) {

	// make sure enough time passed since the last refresh, unless force is true in which case always clear
	if !force && m.lastSessionRefresh.Add(minTimeBetweenSessionRefreshes).After(time.Now()) {
		return
	}

	// clear and release sessions first
	m.clear()

	if err := m.getAndAddSessions(); err != nil {
		m.logger.Warnw("Failed to re-acquire all audio sessions", "error", err)
	} else {
		m.logger.Debug("Re-acquired sessions successfully")
	}
}

// returns true if a session is not currently mapped to any slider, false otherwise
// special sessions (master, system, mic) and device-specific sessions always count as mapped,
// even when absent from the config. this makes sense for every current feature that uses "unmapped sessions"
func (m *sessionMap) sessionMapped(session Session) bool {

	// count master/system/mic as mapped
	if funk.ContainsString([]string{masterSessionName, systemSessionName, inputSessionName}, session.Key()) {
		return true
	}

	// count device sessions as mapped
	if deviceSessionKeyPattern.MatchString(session.Key()) {
		return true
	}

	matchFound := false

	// look through the actual mappings
	m.deej.config.SliderMapping.iterate(func(sliderIdx int, targets []string) {
		for _, target := range targets {

			// ignore special transforms
			if m.targetHasSpecialTransform(target) {
				continue
			}

			// safe to assume this has a single element because we made sure there's no special transform
			target = m.resolveTarget(target)[0]

			if target == session.Key() {
				matchFound = true
				return
			}
		}
	})

	return matchFound
}

func (m *sessionMap) handleSliderMoveEvent(event SliderMoveEvent) {

	// first of all, ensure our session map isn't moldy
	if m.lastSessionRefresh.Add(maxTimeBetweenSessionRefreshes).Before(time.Now()) {
		m.logger.Debug("Stale session map detected on slider move, refreshing")
		m.refreshSessions(true)
	}

	// get the targets mapped to this slider from the config
	targets, ok := m.deej.config.SliderMapping.get(event.SliderID)

	// if slider not found in config, silently ignore
	if !ok {
		return
	}

	targetFound := false
	adjustmentFailed := false

	// for each possible target for this slider...
	for _, target := range targets {
		resolvedTargetIsCurrent := m.targetHasSpecialTransform(strings.ToLower(target)) &&
			strings.TrimPrefix(strings.ToLower(target), specialTargetTransformPrefix) == specialTargetCurrentWindow

		// resolve the target name by cleaning it up and applying any special transformations.
		// depending on the transformation applied, this can result in more than one target name
		resolvedTargets := m.resolveTargetForSlider(target, event.SliderID, true)

		// for each resolved target...
		for _, resolvedTarget := range resolvedTargets {
			if resolvedTargetIsCurrent && m.currentSliderLocked(event.SliderID) {
				continue
			}

			// check the map for matching sessions
			sessions, ok := m.get(resolvedTarget)

			// no sessions matching this target - move on
			if !ok {
				continue
			}

			targetFound = true

			// iterate all matching sessions and adjust the volume of each one
			for _, session := range sessions {
				if session.GetVolume() != event.PercentValue {
					if err := session.SetVolume(event.PercentValue); err != nil {
						m.logger.Warnw("Failed to set target session volume", "error", err)
						adjustmentFailed = true
					}
				}
			}
		}
	}

	// if we still haven't found a target or the volume adjustment failed, maybe look for the target again.
	// processes could've opened since the last time this slider moved.
	// if they haven't, the cooldown will take care to not spam it up
	if !targetFound {
		m.refreshSessions(false)
	} else if adjustmentFailed {

		// performance: the reason that forcing a refresh here is okay is that we'll only get here
		// when a session's SetVolume call errored, such as in the case of a stale master session
		// (or another, more catastrophic failure happens)
		m.refreshSessions(true)
	}
}

func (m *sessionMap) lockCurrentSlider(sliderID int) {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.logger.Debugw("current slider locked", "sliderID", sliderID)
	m.lockedCurrentSliders[sliderID] = time.Now()
}

func (m *sessionMap) unlockCurrentSliders() {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.logger.Debug("current slider locks cleared")

	m.lockedCurrentSliders = make(map[int]time.Time)
}

func (m *sessionMap) currentSliderLocked(sliderID int) bool {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.cleanupExpiredCurrentSliderLocksLocked()
	_, ok := m.lockedCurrentSliders[sliderID]
	return ok
}

func (m *sessionMap) targetHasSpecialTransform(target string) bool {
	return strings.HasPrefix(target, specialTargetTransformPrefix)
}

func (m *sessionMap) resolveTarget(target string) []string {

	// start by ignoring the case
	target = strings.ToLower(target)

	// look for any special targets first, by examining the prefix
	if m.targetHasSpecialTransform(target) {
		return m.applyTargetTransform(strings.TrimPrefix(target, specialTargetTransformPrefix))
	}

	return []string{target}
}

func (m *sessionMap) resolveTargetForSlider(target string, sliderID int, rememberCurrentFallback bool) []string {

	// start by ignoring the case
	target = strings.ToLower(target)

	// look for any special targets first, by examining the prefix
	if m.targetHasSpecialTransform(target) {
		specialTargetName := strings.TrimPrefix(target, specialTargetTransformPrefix)
		if specialTargetName == specialTargetCurrentWindow {
			return m.resolveCurrentWindowTarget(sliderID, rememberCurrentFallback)
		}

		return m.applyTargetTransform(specialTargetName)
	}

	return []string{target}
}

func (m *sessionMap) resolveCurrentWindowTarget(sliderID int, rememberFallback bool) []string {
	currentWindowProcessNames, err := util.GetCurrentWindowProcessNames()

	// silently ignore errors here, as this is on deej's "hot path" (and it could just mean the user's running linux)
	if err != nil {
		return nil
	}

	// ensure names are lowercase and deduplicated
	for targetIdx, target := range currentWindowProcessNames {
		currentWindowProcessNames[targetIdx] = strings.ToLower(target)
	}

	currentWindowProcessNames = funk.UniqString(currentWindowProcessNames)
	filteredTargets := m.filterCurrentWindowTargetsForSlider(sliderID, currentWindowProcessNames)

	if len(filteredTargets) > 0 {
		m.setCurrentTargetKey(filteredTargets[0])
		if rememberFallback {
			m.setLastCurrentTargets(filteredTargets)
		}

		return filteredTargets
	}

	fallbackTargets := m.getLastCurrentTargets()
	fallbackTargets = m.filterCurrentWindowTargetsForSlider(sliderID, fallbackTargets)
	if len(fallbackTargets) > 0 {
		m.setCurrentTargetKey(fallbackTargets[0])
		if rememberFallback {
			m.setLastCurrentTargets(fallbackTargets)
		}

		return fallbackTargets
	}

	if rememberFallback {
		m.setLastCurrentTargets(nil)
	}
	m.setCurrentTargetKey("")
	return fallbackTargets
}

func (m *sessionMap) filterCurrentWindowTargetsForSlider(sliderID int, targets []string) []string {
	filteredTargets := make([]string, 0, len(targets))

	for _, target := range targets {
		if target == "" {
			continue
		}

		if m.isCurrentTargetBlacklisted(target) {
			continue
		}

		if m.targetMappedToOtherSlider(sliderID, target) {
			continue
		}
		/*
			if !m.targetHasAudioSession(target) {
				continue
			}
		*/

		filteredTargets = append(filteredTargets, target)
	}

	return filteredTargets
}

func (m *sessionMap) isCurrentTargetBlacklisted(target string) bool {
	for _, blacklistedTarget := range m.deej.config.CurrentBlacklist {
		if target == blacklistedTarget {
			return true
		}
	}

	return false
}

func (m *sessionMap) targetMappedToOtherSlider(sliderID int, target string) bool {
	mappedToOtherSlider := false

	m.deej.config.SliderMapping.iterate(func(mappedSliderID int, mappedTargets []string) {
		if mappedToOtherSlider || mappedSliderID == sliderID {
			return
		}

		for _, mappedTarget := range mappedTargets {
			mappedTarget = strings.ToLower(mappedTarget)

			// don't compare against transforms when checking static ownership
			if m.targetHasSpecialTransform(mappedTarget) {
				continue
			}

			resolvedMappedTargets := m.resolveTarget(mappedTarget)
			for _, resolvedMappedTarget := range resolvedMappedTargets {
				if resolvedMappedTarget == target {
					mappedToOtherSlider = true
					return
				}
			}
		}
	})

	return mappedToOtherSlider
}

func (m *sessionMap) targetHasAudioSession(target string) bool {
	sessions, ok := m.get(target)
	return ok && len(sessions) > 0
}

func (m *sessionMap) setLastCurrentTargets(targets []string) {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.lastCurrentTargets = append([]string(nil), targets...)
}

func (m *sessionMap) getLastCurrentTargets() []string {
	m.lock.Lock()
	defer m.lock.Unlock()

	return append([]string(nil), m.lastCurrentTargets...)
}

func (m *sessionMap) setCurrentTargetKey(target string) {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.currentTargetKey = strings.ToLower(target)
}

func (m *sessionMap) currentTargetStatus() string {
	m.lock.Lock()
	defer m.lock.Unlock()

	return m.currentTargetKey
}

func (m *sessionMap) currentLockedSliderIDs() []int {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.cleanupExpiredCurrentSliderLocksLocked()

	sliderIDs := make([]int, 0, len(m.lockedCurrentSliders))
	for sliderID := range m.lockedCurrentSliders {
		sliderIDs = append(sliderIDs, sliderID)
	}

	sort.Ints(sliderIDs)
	return sliderIDs
}

func (m *sessionMap) cleanupExpiredCurrentSliderLocksLocked() {
	now := time.Now()

	for sliderID, lockedAt := range m.lockedCurrentSliders {
		if lockedAt.Add(currentSliderLockTimeout).Before(now) {
			delete(m.lockedCurrentSliders, sliderID)
			m.logger.Debugw("current slider lock expired", "sliderID", sliderID, "timeout", currentSliderLockTimeout)
		}
	}
}

func (m *sessionMap) currentSliderIDs() []int {
	sliderIDs := []int{}

	m.deej.config.SliderMapping.iterate(func(sliderID int, targets []string) {
		for _, target := range targets {
			target = strings.ToLower(target)
			if m.targetHasSpecialTransform(target) &&
				strings.TrimPrefix(target, specialTargetTransformPrefix) == specialTargetCurrentWindow {
				sliderIDs = append(sliderIDs, sliderID)
				return
			}
		}
	})

	sort.Ints(sliderIDs)
	return sliderIDs
}

func (m *sessionMap) applyTargetTransform(specialTargetName string) []string {

	// select the transformation based on its name
	switch specialTargetName {

	// get current active window
	case specialTargetCurrentWindow:
		return m.resolveCurrentWindowTarget(-1, false)

	// get currently unmapped sessions
	case specialTargetAllUnmapped:
		targetKeys := make([]string, len(m.unmappedSessions))
		for sessionIdx, session := range m.unmappedSessions {
			targetKeys[sessionIdx] = session.Key()
		}

		return targetKeys
	}

	return nil
}

func (m *sessionMap) add(value Session) {
	m.lock.Lock()
	defer m.lock.Unlock()

	key := value.Key()

	existing, ok := m.m[key]
	if !ok {
		m.m[key] = []Session{value}
	} else {
		m.m[key] = append(existing, value)
	}
}

func (m *sessionMap) get(key string) ([]Session, bool) {
	m.lock.Lock()
	defer m.lock.Unlock()

	value, ok := m.m[key]
	return value, ok
}

func (m *sessionMap) clear() {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.logger.Debug("Releasing and clearing all audio sessions")

	for key, sessions := range m.m {
		for _, session := range sessions {
			session.Release()
		}

		delete(m.m, key)
	}

	m.logger.Debug("Session map cleared")
}

func (m *sessionMap) String() string {
	m.lock.Lock()
	defer m.lock.Unlock()

	sessionCount := 0

	for _, value := range m.m {
		sessionCount += len(value)
	}

	return fmt.Sprintf("<%d audio sessions>", sessionCount)
}
