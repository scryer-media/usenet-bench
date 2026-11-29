package downloadoff

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ExtensionSetting is how Weaver's unwanted-extension list is set for a
// download-off. Weaver's product default fails any job holding a file whose
// final extension is on the list; cleared runs Weaver with the list empty,
// which turns the check off.
type ExtensionSetting string

const (
	ExtensionsDefault ExtensionSetting = "default"
	ExtensionsCleared ExtensionSetting = "cleared"
)

// ParseExtensionSetting reads --weaver-unwanted-extensions. Empty keeps what
// run.json records (default for a new run).
func ParseExtensionSetting(value string) (ExtensionSetting, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return "", nil
	case "default":
		return ExtensionsDefault, nil
	case "cleared", "off", "empty", "none":
		return ExtensionsCleared, nil
	}
	return "", fmt.Errorf("--weaver-unwanted-extensions is default or cleared, not %q", value)
}

// orDefault is the setting a row or record without one ran under.
func (s ExtensionSetting) orDefault() ExtensionSetting {
	if s == "" {
		return ExtensionsDefault
	}
	return s
}

// SettingChange is one resume or rerun that changed a run setting.
type SettingChange struct {
	At      time.Time `json:"at"`
	Setting string    `json:"setting"`
	From    string    `json:"from"`
	To      string    `json:"to"`
}

// settingWeaverUnwantedExtensions names the setting in run.json's changes.
const settingWeaverUnwantedExtensions = "weaver_unwanted_extensions"

// ErrSettingNotApplied is a phase that refused to start because its client
// did not take a setting the run asks for.
var ErrSettingNotApplied = errors.New("a client setting the run asks for could not be applied")

// ExtensionSetter is a client whose unwanted-extension list can be replaced
// and read back. Weaver's held client is one.
type ExtensionSetter interface {
	SetUnwantedExtensions(ctx context.Context, extensions []string) ([]string, error)
	UnwantedExtensions(ctx context.Context) ([]string, error)
}

// clearUnwantedExtensions empties the client's list and reads it back. Both
// the saved list the mutation answers and the list read afterwards must be
// empty.
func clearUnwantedExtensions(ctx context.Context, client QueueClient) error {
	setter, ok := client.(ExtensionSetter)
	if !ok {
		return fmt.Errorf("the client offers no way to set its unwanted extension list")
	}
	saved, err := setter.SetUnwantedExtensions(ctx, []string{})
	if err != nil {
		return err
	}
	if len(saved) != 0 {
		return fmt.Errorf("the client saved the unwanted extension list as %v, not empty", saved)
	}
	current, err := setter.UnwantedExtensions(ctx)
	if err != nil {
		return err
	}
	if len(current) != 0 {
		return fmt.Errorf("the unwanted extension list reads back as %v after clearing it", current)
	}
	return nil
}
