package simslim

// DeviceSummary is the stable, machine-readable representation used by the
// macOS app and other integrations. managedDisabled is omitted for shutdown
// simulators because launchd state can only be read while a simulator is booted.
type DeviceSummary struct {
	Device
	ManagedDisabled *int         `json:"managedDisabled,omitempty"`
	ManagedTotal    int          `json:"managedTotal"`
	StatusError     string       `json:"statusError,omitempty"`
	Memory          *Measurement `json:"memory,omitempty"`
	MemoryError     string       `json:"memoryError,omitempty"`
}

type StatusOutput struct {
	Status
	Verdict string            `json:"verdict"`
	Dropped []DroppedCategory `json:"dropped,omitempty"` // only when `status --dropped` is requested
}

// ServicesOutput is returned by `enable` and `disable`: the managed daemons the
// command changed in the running boot session, and the profile file it saved.
type ServicesOutput struct {
	Action       string   `json:"action"` // "enable" or "disable"
	UDID         string   `json:"udid"`
	Live         bool     `json:"live"`                   // false: the simulator is not booted, only the profile was saved
	Labels       []string `json:"labels"`                 // daemons enabled, or stopped by disable
	NotStarted   []string `json:"notStarted,omitempty"`   // enable: re-enabled, but launchd starts them only at the next boot
	StillEnabled []string `json:"stillEnabled,omitempty"` // disable: kept running for another fully enabled category or the platform
	Saved        string   `json:"saved,omitempty"`        // the profile file --save created or updated
	Auto         bool     `json:"auto,omitempty"`         // services start on demand: the change lasts until the next boot
}

// AutoResult is returned by `auto` and `auto off`.
type AutoResult struct {
	Action      string `json:"action"` // "auto" or "auto-off"
	UDID        string `json:"udid"`
	IdleSeconds int    `json:"idleSeconds,omitempty"`
	Slimmed     int    `json:"slimmed,omitempty"`  // slimmed daemons that start when an installed app asks
	OnDemand    int    `json:"onDemand,omitempty"` // other on-demand daemons that now also stop when idle
	Changed     bool   `json:"changed"`
}

// AutoReport is returned by `auto report`: what a simulator's on-demand services did, from its auto log.
type AutoReport struct {
	UDID        string        `json:"udid"`
	IdleSeconds int           `json:"idleSeconds"`
	Booted      bool          `json:"booted"`         // false: running is not known
	From        string        `json:"from,omitempty"` // RFC 3339 time of the first entry reported
	Services    []AutoService `json:"services"`
	Except      []string      `json:"except"` // categories that keep every slimmed service that started, for `on --except`
}

// AutoService is one on-demand service in an AutoReport.
type AutoService struct {
	Label      string       `json:"label"`
	Slimmed    bool         `json:"slimmed"`              // starts only for apps; false: starts for anyone and stops when idle
	Categories []string     `json:"categories,omitempty"` // a slimmed service's categories
	StartedFor []AutoClient `json:"startedFor,omitempty"` // what a slimmed service started for: an app, a service started for one, or a widget
	UsedBy     []AutoClient `json:"usedBy,omitempty"`     // installed apps that sent it XPC requests
	Refused    []AutoClient `json:"refused,omitempty"`    // other processes a slimmed service refused, or held until their app ran
	Runs       int          `json:"runs"`                 // processes that started for an app, were used, or stopped idle
	IdleExits  int          `json:"idleExits"`
	LastUsed   string       `json:"lastUsed,omitempty"` // RFC 3339
	Running    bool         `json:"running"`
}

// AutoClient is a process in an AutoService.
type AutoClient struct {
	Name string `json:"name"`           // an app's bundle path inside its container (MyApp.app), otherwise the executable
	Path string `json:"path,omitempty"` // empty for a widget on the Home Screen
	App  bool   `json:"app"`
}

// DroppedCategory lists the managed launchd labels a category has disabled on a
// simulator, alongside the feature that stops working as a result.
type DroppedCategory struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Downside string   `json:"downside"`
	Labels   []string `json:"labels"`
}

// SimulatorMutationOutput is returned by simulator-management commands so the
// GUI can refresh and, for clone, select the newly created device.
type SimulatorMutationOutput struct {
	Action     string `json:"action"`
	UDID       string `json:"udid"`
	Name       string `json:"name,omitempty"`
	SourceUDID string `json:"sourceUdid,omitempty"`
	Runtime    string `json:"runtime,omitempty"` // create: the runtime the simulator runs
}

// DoctorOutput reports whether each required feature survives the device's
// current slimming. OK is false when any required feature has a disabled daemon.
type DoctorOutput struct {
	UDID     string          `json:"udid,omitempty"`
	OK       bool            `json:"ok"`
	Features []FeatureStatus `json:"features"`
}

// FeatureStatus is one feature's verdict: the daemons it needs that are down.
type FeatureStatus struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	OK       bool     `json:"ok"`
	Disabled []string `json:"disabled,omitempty"`
}

type DiskMeasurement struct {
	Bytes int64 `json:"bytes"`
}

// TopSim is one booted simulator's live resource snapshot for `simslim top`.
type TopSim struct {
	Device
	ManagedDisabled *int         `json:"managedDisabled,omitempty"`
	ManagedTotal    int          `json:"managedTotal"`
	StatusError     string       `json:"statusError,omitempty"`
	Memory          *Measurement `json:"memory,omitempty"`
	MemoryError     string       `json:"memoryError,omitempty"`
	DiskBytes       *int64       `json:"diskBytes,omitempty"`
}

// TopOutput is the fleet view: every booted simulator plus the summed footprint
// that decides how many more fit.
type TopOutput struct {
	Sims       []TopSim `json:"sims"`
	TotalBytes int64    `json:"totalBytes"`
}

// TopProcesses is one simulator's per-daemon breakdown, the top drill-down.
type TopProcesses struct {
	UDID       string    `json:"udid"`
	Name       string    `json:"name,omitempty"`
	Processes  []Process `json:"processes"`
	TotalBytes int64     `json:"totalBytes"`
}
