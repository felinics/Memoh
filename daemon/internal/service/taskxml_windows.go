package service

import (
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"strings"
)

const (
	taskNamespace      = "http://schemas.microsoft.com/windows/2004/02/mit/task"
	taskPrincipalID    = "User"
	taskLogon          = "InteractiveToken"
	taskRunLevel       = "LeastPrivilege"
	taskExecutionLimit = "PT0S"
)

type taskDefinition struct {
	XMLName  xml.Name `xml:"http://schemas.microsoft.com/windows/2004/02/mit/task Task"`
	Version  string   `xml:"version,attr"`
	Source   string   `xml:"RegistrationInfo>Source"`
	Triggers struct {
		All []logonTrigger `xml:",any"`
	} `xml:"Triggers"`
	Principals []taskPrincipal `xml:"Principals>Principal"`
	Settings   taskSettings    `xml:"Settings"`
	Actions    struct {
		Context string       `xml:"Context,attr"`
		All     []execAction `xml:",any"`
	} `xml:"Actions"`
}

type logonTrigger struct {
	XMLName xml.Name `xml:""`
	Enabled *bool    `xml:"Enabled"`
	UserID  string   `xml:"UserId"`
}

type taskPrincipal struct {
	ID        string `xml:"id,attr"`
	UserID    string `xml:"UserId"`
	LogonType string `xml:"LogonType"`
	RunLevel  string `xml:"RunLevel"`
}

type taskSettings struct {
	Instances          string `xml:"MultipleInstancesPolicy"`
	DisallowBattery    *bool  `xml:"DisallowStartIfOnBatteries"`
	StopOnBattery      *bool  `xml:"StopIfGoingOnBatteries"`
	Enabled            *bool  `xml:"Enabled,omitempty"`
	AllowStart         *bool  `xml:"AllowStartOnDemand,omitempty"`
	RequireIdle        bool   `xml:"RunOnlyIfIdle,omitempty"`
	RequireNetwork     bool   `xml:"RunOnlyIfNetworkAvailable,omitempty"`
	StartWhenAvailable bool   `xml:"StartWhenAvailable"`
	ExecutionTimeLimit string `xml:"ExecutionTimeLimit"`
}

type execAction struct {
	XMLName          xml.Name `xml:""`
	Command          string   `xml:"Command"`
	Arguments        string   `xml:"Arguments"`
	WorkingDirectory string   `xml:"WorkingDirectory"`
}

// The source tag detects accidental edits. It does not grant authority.
func taskSource(launcher, sid, args string) string {
	return fmt.Sprintf("ai.memoh.logon:%x", sha256.Sum256([]byte(launcher+"\x00"+sid+"\x00"+args)))
}

func taskXML(launcher, dir, sid, args string) (string, error) {
	var task taskDefinition
	task.Version = "1.2"
	task.Source = taskSource(launcher, sid, args)
	task.Triggers.All = []logonTrigger{{XMLName: xml.Name{Local: "LogonTrigger"}, UserID: sid, Enabled: new(true)}}
	task.Principals = []taskPrincipal{{ID: taskPrincipalID, UserID: sid, LogonType: taskLogon, RunLevel: taskRunLevel}}
	task.Settings = taskSettings{
		Instances: "IgnoreNew", StartWhenAvailable: true, ExecutionTimeLimit: taskExecutionLimit,
		DisallowBattery: new(false), StopOnBattery: new(false),
	}
	task.Actions.Context = taskPrincipalID
	task.Actions.All = []execAction{{XMLName: xml.Name{Local: "Exec"}, Command: launcher, Arguments: args, WorkingDirectory: dir}}
	data, err := xml.Marshal(task)
	return string(data), err
}

func (task *taskDefinition) matchesUser(sid string) bool {
	if len(task.Triggers.All) != 1 || len(task.Principals) != 1 {
		return false
	}
	tr, p := task.Triggers.All[0], task.Principals[0]
	// Task Scheduler may omit schema defaults on export.
	return tr.XMLName == (xml.Name{Space: taskNamespace, Local: "LogonTrigger"}) && (tr.Enabled == nil || *tr.Enabled) && tr.UserID == sid &&
		p.UserID == sid && p.ID == taskPrincipalID && task.Actions.Context == p.ID && p.LogonType == taskLogon && (p.RunLevel == "" || p.RunLevel == taskRunLevel)
}

// Never run or remove a task with additional triggers, principals or actions.
func checkedTaskArguments(raw, launcher, dir, sid string) (string, bool) {
	// Task Scheduler returns a decoded BSTR with a UTF-16 declaration.
	raw = strings.TrimPrefix(raw, "\ufeff")
	if strings.HasPrefix(raw, "<?xml") {
		_, raw, _ = strings.Cut(raw, "?>")
	}
	var task taskDefinition
	if len(raw) > 64<<10 || xml.Unmarshal([]byte(raw), &task) != nil || !task.matchesUser(sid) || len(task.Actions.All) != 1 {
		return "", false
	}
	a := task.Actions.All[0]
	if a.XMLName != (xml.Name{Space: taskNamespace, Local: "Exec"}) || a.Command != launcher || a.WorkingDirectory != dir || task.Source != taskSource(launcher, sid, a.Arguments) {
		return "", false
	}
	return a.Arguments, task.Settings.valid()
}

// The scheduler defaults both battery restrictions to true. Missing those
// fields would silently disable a laptop's daemon on battery power.
func (s taskSettings) valid() bool {
	return s.ExecutionTimeLimit == taskExecutionLimit && (s.Instances == "" || s.Instances == "IgnoreNew") &&
		s.DisallowBattery != nil && !*s.DisallowBattery && s.StopOnBattery != nil && !*s.StopOnBattery &&
		(s.Enabled == nil || *s.Enabled) && (s.AllowStart == nil || *s.AllowStart) &&
		s.StartWhenAvailable && !s.RequireIdle && !s.RequireNetwork
}
