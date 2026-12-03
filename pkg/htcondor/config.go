package htcondor

import (
	"fmt"
	"os"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
)

// Config describes an HTCondor installation.
type Config struct {
	SidecarPort     string `yaml:"SidecarPort"`
	Socket          string `yaml:"Socket"`
	DataRootFolder  string `yaml:"DataRootFolder"`
	SingularityPath string `yaml:"SingularityPath"`
	SubmitPath      string `yaml:"SubmitPath"`
	QueuePath       string `yaml:"QueuePath"`
	HistoryPath     string `yaml:"HistoryPath"`
	RemovePath      string `yaml:"RemovePath"`
	StatusPath      string `yaml:"StatusPath"`
	TailPath        string `yaml:"TailPath"`
	TransferPath    string `yaml:"TransferPath"`
	ScheddName      string `yaml:"ScheddName"`
	CollectorHost   string `yaml:"CollectorHost"`
}

// LoadConfig loads and validates the backend configuration.
func LoadConfig(path string) (Config, error) {
	var c Config
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return c, err
	}
	if c.SidecarPort == "" {
		c.SidecarPort = "4000"
	}
	if port := os.Getenv("SIDECARPORT"); port != "" {
		c.SidecarPort = port
	}
	if c.SingularityPath == "" {
		c.SingularityPath = "singularity"
	}
	if c.SubmitPath == "" {
		c.SubmitPath = "condor_submit"
	}
	if c.QueuePath == "" {
		c.QueuePath = "condor_q"
	}
	if c.HistoryPath == "" {
		c.HistoryPath = "condor_history"
	}
	if c.RemovePath == "" {
		c.RemovePath = "condor_rm"
	}
	if c.StatusPath == "" {
		c.StatusPath = "condor_status"
	}
	if c.TailPath == "" {
		c.TailPath = "condor_tail"
	}
	if c.TransferPath == "" {
		c.TransferPath = "condor_transfer_data"
	}
	if err := c.validate(); err != nil {
		return c, err
	}
	return c, nil
}

func (c Config) validate() error {
	if err := batchsystem.ValidateWorkloadRoot(c.DataRootFolder); err != nil {
		return err
	}
	if c.Socket != "" && (!strings.HasPrefix(c.Socket, "unix://") || strings.TrimPrefix(c.Socket, "unix://") == "") {
		return fmt.Errorf("Socket must be empty or a unix:// path")
	}
	if c.CollectorHost != "" && c.ScheddName == "" {
		return fmt.Errorf("CollectorHost requires ScheddName")
	}
	return nil
}
