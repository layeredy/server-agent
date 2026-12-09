package main


type hardwareSection struct {
	Available  bool            `json:"available"`
	Error      string          `json:"error,omitempty"`
	CpuTempC   *float64        `json:"cpuTempC"`
	Sensors    []sensorInfo    `json:"sensors"`
	Gpus       []gpuInfo       `json:"gpus"`
	Interfaces []interfaceInfo `json:"interfaces"`
}

func collectHardware(gpus *gpuCollector, net *netSampler) hardwareSection {
	sensors := readSensors()
	sec := hardwareSection{
		Available:  true,
		CpuTempC:   cpuTemperature(sensors),
		Sensors:    sensors,
		Gpus:       gpus.get(),
		Interfaces: net.sample().interfaces,
	}
	if sec.Sensors == nil {
		sec.Sensors = []sensorInfo{}
	}
	if sec.Gpus == nil {
		sec.Gpus = []gpuInfo{}
	}
	if sec.Interfaces == nil {
		sec.Interfaces = []interfaceInfo{}
	}
	return sec
}
