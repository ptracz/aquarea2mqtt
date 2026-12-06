package main

import (
	"context"
	"encoding/json"
	"flag"
	"io/ioutil"
	"log"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
)

const configFileOther = "options.json"
const configFileWindows = "options.json"

// optionFileFlag overrides the config file location, e.g.
// ./aquarea2mqtt -optionFile /path/to/options.json
var optionFileFlag = flag.String("optionFile", "", "path to the options.json config file (default: "+configFileOther+" outside Windows, "+configFileWindows+" on Windows)")

type configType struct {
	AquareaServiceCloudURL      string
	AquareaServiceCloudLogin    string
	AquareaServiceCloudPassword string
	AquareaTimeout              string
	PoolInterval                string
	LogSecOffset                int64

	MqttServer    string
	MqttPort      int
	MqttLogin     string
	MqttPass      string
	MqttClientID  string
	MqttKeepalive string
}

func readConfig() configType {
	var config configType
	configFile := *optionFileFlag
	if configFile == "" {
		if runtime.GOOS == "windows" {
			configFile = configFileWindows
		} else {
			configFile = configFileOther
		}
	}

	data, err := ioutil.ReadFile(configFile)
	if err != nil {
		log.Fatal(err)
	}

	err = json.Unmarshal(data, &config)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("Loaded config from %s (MqttKeepalive=%q, PoolInterval=%q)", configFile, config.MqttKeepalive, config.PoolInterval)
	return config
}

func main() {
	flag.Parse()
	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
	config := readConfig()

	dataChannel := make(chan map[string]string, 10)
	commandChannel := make(chan aquareaCommand, 10)
	// buffered: a transient stall on the MQTT side must not be able to wedge
	// the aquarea handler on a status send (single consumer keeps FIFO order)
	statusChannel := make(chan bool, 10) // offline-online

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)

	go mqttHandler(ctx, &wg, config, dataChannel, commandChannel, statusChannel)
	go aquareaHandler(ctx, &wg, config, dataChannel, commandChannel, statusChannel)

	termChan := make(chan os.Signal, 1)
	signal.Notify(termChan, syscall.SIGINT, syscall.SIGTERM)
	<-termChan
	log.Println("Shutting down")
	cancel()
	wg.Wait()
	log.Println("Shut down complete")
}
