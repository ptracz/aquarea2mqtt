package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const translationFile = "translation.json"

// for passing MQTT set commands via channel
type aquareaCommand struct {
	deviceID string
	setting  string
	value    string
}
type aquareaFunctionDescription struct {
	Name          string            `json:"name"`
	Kind          string            `json:"kind"`
	Values        map[string]string `json:"values"`
	reverseValues map[string]string
}

type aquareaLogItem struct {
	Name   string
	Unit   string
	Values map[string]string
}

type aquarea struct {
	AquareaServiceCloudURL      string
	AquareaServiceCloudLogin    string
	AquareaServiceCloudPassword string
	logSecOffset                int64
	dataChannel                 chan map[string]string
	statusChannel               chan bool

	httpClient         http.Client
	valueTranslations  map[string]string                      // xxxx-yyyy codes translation to messages
	reverseValueTrans  map[string]string                      // message to xxxx-yyyy code translation
	usersMap           map[string]aquareaEndUserJSON          // list of users (devices) linked to an account
	translation        map[string]*aquareaFunctionDescription // function name meaning
	reverseTranslation map[string]string                      // map of friendly names to Aquarea meaningless ones
	logItems           []aquareaLogItem                       // table with names of log items (statistics view)
	warned             map[string]bool                        // warnings already logged, to avoid repeating them on every poll
	aquareaSettings    aquareaFunctionSettingGetJSON          // needs be cached, contains info relevant for changing settings
	online             bool                                   // last announced availability, starts false to pair with the MQTT side's initial offline; only the aquarea handler goroutine touches it, so no locking is needed
}

func aquareaHandler(ctx context.Context, wg *sync.WaitGroup, config configType, dataChannel chan map[string]string, commandChannel chan aquareaCommand, statusChannel chan bool) {
	defer wg.Done()
	log.Println("Starting Aquarea Service Cloud handler")
	var aquareaInstance aquarea
	// strip the trailing slash so API paths can uniformly start with one
	aquareaInstance.AquareaServiceCloudURL = strings.TrimSuffix(config.AquareaServiceCloudURL, "/")
	aquareaInstance.AquareaServiceCloudLogin = config.AquareaServiceCloudLogin
	aquareaInstance.AquareaServiceCloudPassword = config.AquareaServiceCloudPassword
	aquareaInstance.logSecOffset = config.LogSecOffset
	aquareaInstance.dataChannel = dataChannel
	aquareaInstance.statusChannel = statusChannel
	aquareaInstance.usersMap = make(map[string]aquareaEndUserJSON)

	aquareaInstance.loadTranslations(translationFile)

	poolInterval, err := time.ParseDuration(config.PoolInterval)
	if err != nil {
		log.Fatal(err)
	}

	timeout, err := time.ParseDuration(config.AquareaTimeout)
	if err != nil {
		log.Fatal(err)
	}
	cookieJar, _ := cookiejar.New(nil)
	aquareaInstance.httpClient = http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext:     dnsFallbackDialContext(timeout),
		},
		Jar:     cookieJar,
		Timeout: timeout,
	}

	log.Println("Attempting to log in to Aquarea Service Cloud")
	for !aquareaInstance.aquareaSetup() {
		// keep retrying until the login succeeds; sleeping keeps a failing
		// login from hammering the service
		time.Sleep(poolInterval)
	}
	log.Println("Logged in to Aquarea Service Cloud")

	ticker := time.NewTicker(poolInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			aquareaInstance.feedDataFromAquarea()
		case command := <-commandChannel:
			aquareaInstance.sendSetting(command)
		case <-ctx.Done():
			return
		}
	}
}

// translationLogItem is the per-index metadata for log items in translation.json
type translationLogItem struct {
	Name   string            `json:"name"`
	Unit   string            `json:"unit"`
	Values map[string]string `json:"values"`
}

func (aq *aquarea) loadTranslations(filename string) {
	// Load JSON with translations from Aquarea cryptic names
	data, err := ioutil.ReadFile(filename)
	if err != nil {
		log.Fatal(err)
	}

	// translation.json holds function descriptions plus optional
	// valueTranslations and statisticsNames sections
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		log.Fatal(err)
	}

	// cryptic xxxx-yyyy code -> human readable value name
	if rawValueTranslations, ok := raw["valueTranslations"]; ok {
		aq.valueTranslations = make(map[string]string)
		if err := json.Unmarshal(rawValueTranslations, &aq.valueTranslations); err != nil {
			log.Fatal(err)
		}
		// build reverse map for sending settings to the device
		aq.reverseValueTrans = make(map[string]string)
		for code, name := range aq.valueTranslations {
			aq.reverseValueTrans[name] = code
		}
	}

	// log items (statistics view) names and units, keyed by log index
	var statisticsNames map[string]translationLogItem
	if rawStatisticsNames, ok := raw["statisticsNames"]; ok {
		if err := json.Unmarshal(rawStatisticsNames, &statisticsNames); err != nil {
			log.Fatal(err)
		}
	}
	for idx, item := range statisticsNames {
		i, convErr := strconv.Atoi(idx)
		if convErr != nil {
			log.Fatalf("Invalid statistics index %q in translation.json", idx)
		}
		if i >= len(aq.logItems) {
			newItems := make([]aquareaLogItem, i+1)
			copy(newItems, aq.logItems)
			aq.logItems = newItems
		}
		aq.logItems[i] = aquareaLogItem{Name: item.Name, Unit: item.Unit, Values: item.Values}
	}
	// fill gaps so log index -> name lookup never misses
	for i := range aq.logItems {
		if aq.logItems[i].Name == "" {
			aq.logItems[i].Name = fmt.Sprintf("LogItem%d", i)
		}
	}
	if len(aq.logItems) == 0 {
		// no statistics metadata - use a default range with placeholder names
		// so log values can be discovered and named in translation.json
		log.Println("No statisticsNames in translation.json - using default log item indices 0-29 with placeholder names")
		aq.logItems = make([]aquareaLogItem, 30)
		for i := range aq.logItems {
			aq.logItems[i].Name = fmt.Sprintf("LogItem%d", i)
		}
	}

	// remove the non-function sections and unmarshal the rest as function descriptions
	delete(raw, "valueTranslations")
	delete(raw, "statisticsNames")
	cleanData, err := json.Marshal(raw)
	if err != nil {
		log.Fatal(err)
	}
	if err := json.Unmarshal(cleanData, &aq.translation); err != nil {
		log.Fatal(err)
	}

	// add reverse Value translation
	for kDescr, descr := range aq.translation {
		aq.translation[kDescr].reverseValues = make(map[string]string)
		for k, v := range descr.Values {
			descr.reverseValues[v] = k
		}
	}

	// create reverse map i.e. aquareaFunctionDescription.Name to key
	aq.reverseTranslation = make(map[string]string)
	for key, value := range aq.translation {
		if strings.Contains(key, "setting-user-select") {
			// can't do a reverse map of everything as there are duplicates
			// besides, we need it for settings only
			aq.reverseTranslation[value.Name] = key
		}
	}
}

// selectDevice sets the currently selected device in the cloud session.
// The data APIs (status, settings, log) only return data for the device
// selected this way.
func (aq *aquarea) selectDevice(user aquareaEndUserJSON) error {
	// functionUserInformation is an HTML page route (no /api/ prefix, like
	// installer/home) - it answers with a page even when the session is fine,
	// so only transport errors are meaningful here
	_, err := aq.httpPost(aq.AquareaServiceCloudURL+"/installer/functionUserInformation", url.Values{
		"var.functionSelectedGwUid": {user.GwUID},
	})
	return err
}

func (aq *aquarea) feedDataFromAquarea() {
	for _, user := range aq.usersMap {
		// Select this device in the session first
		if err := aq.selectDevice(user); err != nil {
			// a transport failure here means the cloud is unreachable (network,
			// DNS or a server hang) - not that the session expired, so don't
			// waste a login attempt: report offline and retry on the next poll.
			// If the session expired in the meantime, the data endpoints of the
			// next poll surface it and sessionLost() triggers the re-login
			aq.setStatus(false)
			log.Println(err)
			log.Println("Aquarea Service Cloud unreachable - will retry on next poll")
			return
		}

		// Get settings from the device
		settings, err := aq.getDeviceSettings(user)
		if err != nil {
			if aq.sessionLost("fetching settings", err) {
				return
			}
		} else {
			aq.deliverData(settings)
		}

		// Send device status
		deviceStatus, err := aq.parseDeviceStatus(user)
		if err != nil {
			if aq.sessionLost("fetching status", err) {
				return
			}
		} else {
			aq.deliverData(deviceStatus)
		}

		// Send device logs
		logData, err := aq.getDeviceLogInformation(user)
		if err != nil {
			if aq.sessionLost("fetching log", err) {
				return
			}
		} else {
			aq.deliverData(logData)
		}
	}
}

// setStatus announces availability to the MQTT side, but only acts when the
// state actually changed: a long outage must not re-announce "offline" on
// every poll, and the transition log is what tells an operator that the
// bridge recovered. Only the aquarea handler goroutine calls this, so the
// plain bool field needs no locking
func (aq *aquarea) setStatus(online bool) {
	if aq.online == online {
		return
	}
	aq.online = online
	if online {
		log.Println("Aquarea Service Cloud connection restored - reporting online")
	} else {
		log.Println("Aquarea Service Cloud connection lost - reporting offline")
	}
	// log before sending, so the transition is visible even while the channel is full
	aq.statusChannel <- online
}

// deliverData hands a payload to the MQTT side and marks the cloud connection
// online: data that arrived proves the cloud is reachable and the session is
// valid, so availability is restored even when no re-login was needed
func (aq *aquarea) deliverData(data map[string]string) {
	aq.dataChannel <- data
	aq.setStatus(true)
}

// sessionLost reports a fetch error and, when it means the cloud session is no
// longer valid, marks the integration offline and re-logs in. Returns true in
// that case so the caller can stop polling for the rest of the cycle - the
// next tick picks up with the fresh session (or retries the login).
func (aq *aquarea) sessionLost(what string, err error) bool {
	if !errors.Is(err, errSessionExpired) {
		log.Println(err)
		return false
	}
	log.Printf("Session expired while %s - will attempt to log in again", what)
	aq.setStatus(false)
	aq.aquareaSetup()
	return true
}

// lookupValue translates a cryptic value code (xxxx-yyyy) to a human readable
// name using valueTranslations. Unknown codes are logged once and returned as-is.
func (aq *aquarea) lookupValue(setting, code string) string {
	if code == "" {
		return ""
	}
	if name, ok := aq.valueTranslations[code]; ok {
		return name
	}
	aq.warnOnce("value:"+code, "No value translation for %s (code %q) - add it to valueTranslations in translation.json", setting, code)
	return code
}

// warnOnce logs a warning only the first time for a given key
func (aq *aquarea) warnOnce(key, format string, args ...interface{}) {
	if aq.warned == nil {
		aq.warned = make(map[string]bool)
	}
	if !aq.warned[key] {
		aq.warned[key] = true
		log.Printf(format, args...)
	}
}
