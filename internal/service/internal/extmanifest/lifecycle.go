package extmanifest

import (
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Stage permissions are separate from the connector's normal API permissions.
const (
	LifecycleStorage         = "storage"
	LifecyclePublicInternet  = "public_internet"
	LifecyclePrivateListener = "private_listener"
	LifecycleAccountSettings = "account_settings"

	DefaultLifecycleTimeoutSeconds = 60
	MaxLifecycleTimeoutSeconds     = 600
)

// Lifecycle describes the static work declared by a lifecycle-aware connector.
// An omitted finite stage has no commands. Active is the long-lived process.
type Lifecycle struct {
	Install *LifecycleStage   `yaml:"install,omitempty"`
	Active  LifecycleActive   `yaml:"active"`
	Upgrade *LifecycleUpgrade `yaml:"upgrade,omitempty"`
	Remove  *LifecycleStage   `yaml:"remove,omitempty"`
}

// DeclaresLifecycle identifies a stored contract 2 document before validating
// its active-stage permissions. A legacy document has no lifecycle runtime.
func DeclaresLifecycle(data []byte) bool {
	var header struct {
		Contract int `yaml:"contract"`
	}
	_ = yaml.Unmarshal(data, &header)
	return header.Contract == LifecycleContract
}

type LifecycleStage struct {
	Permissions LifecyclePermissions `yaml:"permissions"`
	Warnings    []string             `yaml:"warnings,omitempty"`
	Steps       []LifecycleStep      `yaml:"steps"`
}

type LifecycleActive struct {
	Command     LifecycleCommand     `yaml:"command"`
	Permissions LifecyclePermissions `yaml:"permissions"`
}

type LifecycleUpgrade struct {
	LifecycleStage `yaml:",inline"`
	// Reversible is an author declaration about external effects. Reversal
	// still needs confirmation before it counts as a successful rollback.
	Reversible *LifecycleBool `yaml:"reversible,omitempty"`
}

type LifecycleStep struct {
	ID             string           `yaml:"id"`
	Name           string           `yaml:"name"`
	Description    string           `yaml:"description,omitempty"`
	Warnings       []string         `yaml:"warnings,omitempty"`
	Command        LifecycleCommand `yaml:"command"`
	RetrySafe      LifecycleBool    `yaml:"retry_safe,omitempty"`
	TimeoutSeconds LifecycleTimeout `yaml:"timeout_seconds,omitempty"`
}

// LifecycleCommand is a literal argv. Reject YAML scalar coercion and null
// arguments, which would silently change the command the author supplied.
type LifecycleCommand []string

func (c *LifecycleCommand) UnmarshalYAML(node *yaml.Node) error {
	args, err := lifecycleStrings("command", node)
	*c = args
	return err
}

// LifecyclePermissions is a list of named stage rights.
type LifecyclePermissions []string

func (p *LifecyclePermissions) UnmarshalYAML(node *yaml.Node) error {
	permissions, err := lifecycleStrings("permissions", node)
	*p = permissions
	return err
}

func lifecycleStrings(key string, node *yaml.Node) ([]string, error) {
	if node.Kind != yaml.SequenceNode {
		return nil, refuse(key, "use a list of strings on line %d", node.Line)
	}
	values := make([]string, 0, len(node.Content))
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.ShortTag() != "!!str" {
			return nil, refuse(key, "use a string on line %d", item.Line)
		}
		values = append(values, item.Value)
	}
	return values, nil
}

// LifecycleBool accepts YAML booleans only. In particular, YAML 1.1 words
// such as "on" cannot be accidentally treated as retry approval.
type LifecycleBool bool

func (b *LifecycleBool) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!bool" ||
		(!strings.EqualFold(node.Value, "true") && !strings.EqualFold(node.Value, "false")) {
		return fmt.Errorf("line %d: expected a boolean", node.Line)
	}
	return node.Decode((*bool)(b))
}

// LifecycleTimeout is an integral, positive number of seconds on the wire.
type LifecycleTimeout int

func (t *LifecycleTimeout) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!int" {
		return refuse("timeout_seconds", "use an integer on line %d", node.Line)
	}
	if err := node.Decode((*int)(t)); err != nil {
		return err
	}
	if *t < 1 || *t > MaxLifecycleTimeoutSeconds {
		return refuse("timeout_seconds", "use 1 to %d seconds on line %d", MaxLifecycleTimeoutSeconds, node.Line)
	}
	return nil
}

func checkLifecycle(lifecycle *Lifecycle) error {
	if err := checkLifecycleCommand("lifecycle.active.command", lifecycle.Active.Command); err != nil {
		return err
	}
	if err := checkLifecyclePermissions("active", lifecycle.Active.Permissions); err != nil {
		return err
	}
	if err := checkLifecycleStage("install", lifecycle.Install); err != nil {
		return err
	}
	if upgrade := lifecycle.Upgrade; upgrade != nil {
		if err := checkLifecycleStage("upgrade", &upgrade.LifecycleStage); err != nil {
			return err
		}
		if contains(upgrade.Permissions, LifecyclePublicInternet) && upgrade.Reversible == nil {
			return refuse("lifecycle.upgrade.reversible", "declare whether the upgrade's external effects can be reversed")
		}
	}
	return checkLifecycleStage("remove", lifecycle.Remove)
}

func checkLifecyclePermissions(stage string, permissions []string) error {
	for i, permission := range permissions {
		k := fmt.Sprintf("lifecycle.%s.permissions[%d]", stage, i)
		switch permission {
		case LifecycleStorage, LifecyclePublicInternet:
		case "egress":
			return refuse(k, "host-scoped egress is unavailable; broad access requires a new public_internet request and approval")
		case LifecyclePrivateListener:
			if stage != "active" {
				return refuse(k, "private_listener is available only in lifecycle.active")
			}
		case LifecycleAccountSettings:
			if stage != "remove" {
				return refuse(k, "account_settings is available only in lifecycle.remove")
			}
		default:
			return refuse(k, "use storage, public_internet, private_listener or account_settings")
		}
		if contains(permissions[:i], permission) {
			return refuse(k, "this permission is listed twice")
		}
	}
	return nil
}

var stepIDRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func checkLifecycleStage(name string, stage *LifecycleStage) error {
	if stage == nil {
		return nil
	}
	if err := checkLifecyclePermissions(name, stage.Permissions); err != nil {
		return err
	}
	key := "lifecycle." + name
	if err := checkLifecycleWarnings(key+".warnings", stage.Warnings); err != nil {
		return err
	}
	if len(stage.Steps) == 0 {
		return refuse(key+".steps", "list at least one step")
	}
	seen := make(map[string]bool, len(stage.Steps))
	for i := range stage.Steps {
		step := &stage.Steps[i]
		k := fmt.Sprintf("%s.steps[%d]", key, i)
		if !stepIDRe.MatchString(step.ID) {
			return refuse(k+".id", "use a lower case letter then up to 31 lower case letters, digits, dashes and underscores")
		}
		if seen[step.ID] {
			return refuse(k+".id", "another step in this stage uses this ID")
		}
		seen[step.ID] = true
		if strings.TrimSpace(step.Name) == "" {
			return refuse(k+".name", "this is required")
		}
		if err := text(k+".name", step.Name, 60, true); err != nil {
			return err
		}
		if err := text(k+".description", step.Description, 300, false); err != nil {
			return err
		}
		if err := checkLifecycleWarnings(k+".warnings", step.Warnings); err != nil {
			return err
		}
		if err := checkLifecycleCommand(k+".command", step.Command); err != nil {
			return err
		}
		if step.TimeoutSeconds == 0 {
			step.TimeoutSeconds = DefaultLifecycleTimeoutSeconds
		}
	}
	return nil
}

func checkLifecycleWarnings(key string, warnings []string) error {
	for i, warning := range warnings {
		if err := text(fmt.Sprintf("%s[%d]", key, i), warning, 300, true); err != nil {
			return err
		}
	}
	return nil
}

func checkLifecycleCommand(key string, args LifecycleCommand) error {
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return refuse(key, "list an executable followed by its arguments")
	}
	for i, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return refuse(fmt.Sprintf("%s[%d]", key, i), "command arguments cannot contain a null byte")
		}
	}
	return nil
}
