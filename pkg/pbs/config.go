package pbs

import (
	"fmt"
	"os"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/intertwin-eu/interlink-slurm-plugin/pkg/batchsystem"
)

// Config describes an OpenPBS installation using a shared job filesystem.
type Config struct {
	SidecarPort     string `yaml:"SidecarPort"`
	Socket          string `yaml:"Socket"`
	DataRootFolder  string `yaml:"DataRootFolder"`
	SingularityPath string `yaml:"SingularityPath"`
	QsubPath        string `yaml:"QsubPath"`
	QstatPath       string `yaml:"QstatPath"`
	QdelPath        string `yaml:"QdelPath"`
	Queue           string `yaml:"Queue"`
}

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
	if c.QsubPath == "" {
		c.QsubPath = "qsub"
	}
	if c.QstatPath == "" {
		c.QstatPath = "qstat"
	}
	if c.QdelPath == "" {
		c.QdelPath = "qdel"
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
	if c.Queue != "" && !queuePattern.MatchString(c.Queue) {
		return fmt.Errorf("invalid PBS queue %q", c.Queue)
	}
	return nil
}
