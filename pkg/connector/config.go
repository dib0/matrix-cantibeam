package connector

import (
	_ "embed"
	"fmt"
	"strings"
	"text/template"
	"time"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

//go:embed example-config.yaml
var exampleConfig string

// Config is the bridge's own part of the config file (under "network").
type Config struct {
	PortalURL           string `yaml:"portal_url"`
	DeviceName          string `yaml:"device_name"`
	PollInterval        int    `yaml:"poll_interval"`
	InitialMessages     int    `yaml:"initial_messages"`
	DisplaynameTemplate string `yaml:"displayname_template"`

	displaynameTemplate *template.Template `yaml:"-"`
}

type umConfig Config

// UnmarshalYAML reads the config and its name template.
func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode((*umConfig)(c)); err != nil {
		return err
	}
	return c.parseTemplate()
}

func (c *Config) parseTemplate() (err error) {
	text := c.DisplaynameTemplate
	if strings.TrimSpace(text) == "" {
		text = "{{.Name}}"
	}
	c.displaynameTemplate, err = template.New("displayname").Parse(text)
	return err
}

// FormatDisplayname gives the Matrix name of the Cantibeam member called name.
func (c *Config) FormatDisplayname(name string) string {
	if c.displaynameTemplate == nil {
		if c.parseTemplate() != nil {
			return name
		}
	}
	var out strings.Builder
	if err := c.displaynameTemplate.Execute(&out, struct{ Name string }{name}); err != nil {
		return name
	}
	return out.String()
}

func (c *Config) pollInterval() time.Duration {
	return time.Duration(min(max(c.PollInterval, 2), 300)) * time.Second
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "portal_url")
	helper.Copy(up.Str, "device_name")
	helper.Copy(up.Int, "poll_interval")
	helper.Copy(up.Int, "initial_messages")
	helper.Copy(up.Str, "displayname_template")
}

// GetConfig gives the example of the bridge's own config, where it is read into, and how an older file
// is brought up to date.
func (c *Connector) GetConfig() (string, any, up.Upgrader) {
	return exampleConfig, &c.Config, up.SimpleUpgrader(upgradeConfig)
}

// ValidateConfig refuses to start with a config the bridge cannot work with.
func (c *Connector) ValidateConfig() error {
	if _, err := cantibeam.ParsePortal(c.Config.PortalURL); err != nil {
		return fmt.Errorf("network.portal_url: %w", err)
	}
	return nil
}
