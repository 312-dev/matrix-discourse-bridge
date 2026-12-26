// matrix-discourse-bridge - A Matrix-Discourse puppeting bridge.
// Copyright (C) 2026 Grayson Adams
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	_ "embed"
	"strings"
	"text/template"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

//go:embed example-config.yaml
var ExampleConfig string

type Config struct {
	AppName               string   `yaml:"app_name"`
	DisplaynameTemplate   string   `yaml:"displayname_template"`
	Forums                []string `yaml:"forums"`
	InitialTopicLimit     int      `yaml:"initial_topic_limit"`
	MaxTopicAgeDays       int      `yaml:"max_topic_age_days"`
	MuteUnwatchedTopics   bool     `yaml:"mute_unwatched_topics"`
	SyncIntervalHours     int      `yaml:"sync_interval_hours"`
	RequestsPerMinute     int      `yaml:"requests_per_minute"`
	RequestsPerDay        int      `yaml:"requests_per_day"`
	AllowPrivateAddresses bool     `yaml:"allow_private_addresses"`

	displaynameTemplate *template.Template
}

type umConfig Config

func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode((*umConfig)(c)); err != nil {
		return err
	}
	var err error
	c.displaynameTemplate, err = template.New("displayname").Parse(c.DisplaynameTemplate)
	return err
}

func (c *Config) FormatDisplayname(user *discourse.User) string {
	var buf strings.Builder
	if err := c.displaynameTemplate.Execute(&buf, user); err != nil || strings.TrimSpace(buf.String()) == "" {
		return user.Username
	}
	return strings.TrimSpace(buf.String())
}

// AllowsForum checks an address against the configured list.
func (c *Config) AllowsForum(forum string) bool {
	if len(c.Forums) == 0 {
		return true
	}
	for _, allowed := range c.Forums {
		if _, rest, found := strings.Cut(allowed, "://"); found {
			allowed = rest
		}
		if strings.EqualFold(strings.TrimRight(allowed, "/"), forum) {
			return true
		}
	}
	return false
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "app_name")
	helper.Copy(up.Str, "displayname_template")
	helper.Copy(up.List, "forums")
	helper.Copy(up.Int, "initial_topic_limit")
	helper.Copy(up.Int, "max_topic_age_days")
	helper.Copy(up.Bool, "mute_unwatched_topics")
	helper.Copy(up.Int, "sync_interval_hours")
	helper.Copy(up.Int, "requests_per_minute")
	helper.Copy(up.Int, "requests_per_day")
	helper.Copy(up.Bool, "allow_private_addresses")
}

func (dc *DiscourseConnector) GetConfig() (string, any, up.Upgrader) {
	return ExampleConfig, &dc.Config, &up.StructUpgrader{
		SimpleUpgrader: up.SimpleUpgrader(upgradeConfig),
		Base:           ExampleConfig,
	}
}
