/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package integration

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// fileSuffix is added to the variable of a secret for the file that has it.
const fileSuffix = "_FILE"

// maxSecretFile is more than any credential has.
const maxSecretFile = 64 << 10

type settings struct {
	provider string
	values   map[string]string
}

func (s settings) Get(variable string) string {
	value, ok := s.values[variable]
	if !ok {
		panic(fmt.Sprintf("integration %q: %s is not one of its settings", s.provider, variable))
	}
	return value
}

// Configured is what became of the settings of a provider.
type Configured struct {
	Descriptor Descriptor
	// Instance is nil if it isn't configured, or if Err is set.
	Instance Instance
	// Set are the variables with a value, also those that have it in a file.
	Set map[string]bool
	// Err says what is wrong with the settings.
	Err error
}

// Configure makes an instance if all required settings are there. It returns an error
// if only some settings are, because that is a mistake.
func (p Provider) Configure(lookup func(string) (string, bool), deps Deps) Configured {
	c := Configured{Descriptor: p.Descriptor, Set: map[string]bool{}}
	env := settings{provider: p.Descriptor.ID, values: map[string]string{}}
	var missing, alternatives []string
	one := false
	for _, s := range p.Descriptor.Settings {
		value, err := s.read(lookup)
		if err != nil {
			c.Err = errors.Join(c.Err, err)
		}
		c.Set[s.Variable] = value != ""
		if value == "" {
			value = s.Default
			if s.Required && err == nil {
				missing = append(missing, s.Variable)
			}
		}
		if s.Alternative {
			alternatives = append(alternatives, s.Variable)
			one = one || c.Set[s.Variable]
		}
		env.values[s.Variable] = value
	}
	if len(alternatives) > 0 && !one {
		missing = append(missing, strings.Join(alternatives, " or "))
	}
	some := false
	for _, set := range c.Set {
		some = some || set
	}
	switch {
	case c.Err != nil:
		return c
	case len(missing) > 0 && some:
		c.Err = fmt.Errorf("%s must be set too", strings.Join(missing, " and "))
		return c
	case len(missing) > 0:
		return c
	}
	if c.Instance, c.Err = p.New(env, deps); c.Err != nil {
		c.Instance = nil
	} else if c.Instance == nil {
		c.Err = errors.New("it can't be used")
	}
	return c
}

func (s Setting) read(lookup func(string) (string, bool)) (string, error) {
	value, _ := lookup(s.Variable)
	value = strings.TrimSpace(value)
	if !s.Secret {
		return value, nil
	}
	path, _ := lookup(s.Variable + fileSuffix)
	switch {
	case path == "":
		return value, nil
	case value != "":
		return "", fmt.Errorf("%s and %s are both set", s.Variable, s.Variable+fileSuffix)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSecretFile {
		return "", fmt.Errorf("the file in %s can't be read", s.Variable+fileSuffix)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("the file in %s can't be read", s.Variable+fileSuffix)
	}
	if value = strings.TrimSpace(string(content)); value == "" {
		return "", fmt.Errorf("the file in %s is empty", s.Variable+fileSuffix)
	}
	return value, nil
}
