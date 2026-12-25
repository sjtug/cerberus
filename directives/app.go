package directives

import (
	"github.com/caddyserver/caddy/v2"
	"github.com/sjtug/cerberus/core"
	"github.com/sjtug/cerberus/internal/hashwx"
)

// App is the global configuration for cerberus.
// Each Caddy generation holds an immutable Config snapshot while sharing
// compatible runtime InstanceState across reloads.
type App struct {
	core.Config
	instance *core.Instance
}

func (c *App) GetInstance() *core.Instance {
	return c.instance
}

func (c *App) Provision(context caddy.Context) error {
	err := c.Config.Provision(context.Logger())
	if err != nil {
		return err
	}
	if err := c.Config.Validate(); err != nil {
		return err
	}

	context.Logger().Debug("cerberus instance provision")

	instance, err := core.PrepareInstance(c.Config, context.Logger())
	if err != nil {
		return err
	}

	c.instance = instance

	return hashwx.Init()
}

func (c *App) Validate() error {
	return c.Config.Validate()
}

func (c *App) Start() error {
	core.CommitInstance(c.instance)
	return nil
}

func (c *App) Stop() error {
	return nil
}

func (c *App) Cleanup() error {
	if c.instance != nil {
		core.ReleaseInstance(c.instance)
		c.instance = nil
	}
	return nil
}

func (App) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "cerberus",
		New: func() caddy.Module { return new(App) },
	}
}

var (
	_ caddy.App          = (*App)(nil)
	_ caddy.Provisioner  = (*App)(nil)
	_ caddy.Validator    = (*App)(nil)
	_ caddy.CleanerUpper = (*App)(nil)
)
