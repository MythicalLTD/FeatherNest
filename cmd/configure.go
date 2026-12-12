package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/mythicalltd/feathernest/internal/config"
)

var (
	cfgTokenID    string
	cfgToken      string
	cfgPortStart  int
	cfgPortEnd    int
	cfgPublicHost string
	cfgAPIPort    int
	cfgQuota      string
	cfgOverwrite  bool
)

var configureCmd = &cobra.Command{
	Use:   "configure",
	Short: "Write a config.yml with a fresh API token",
	Long: `Writes a configuration file with defaults and a random API token.
Paste the printed token ID and token into FeatherPanel when you add this
FeatherNest node, or pass the values FeatherPanel generated with --token-id
and --token.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if _, err := os.Stat(configPath); err == nil && !cfgOverwrite {
			return fmt.Errorf("%s already exists, pass --overwrite to replace it", configPath)
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		c := config.Default()
		c.UUID = uuid.NewString()
		c.TokenID = cfgTokenID
		if c.TokenID == "" {
			c.TokenID = config.RandomToken(8)
		}
		c.Token = cfgToken
		if c.Token == "" {
			c.Token = config.RandomToken(32)
		}
		if cfgPortStart > 0 {
			c.Ports.Start = cfgPortStart
		}
		if cfgPortEnd > 0 {
			c.Ports.End = cfgPortEnd
		}
		if cfgAPIPort > 0 {
			c.API.Port = cfgAPIPort
		}
		if cfgQuota != "" {
			c.System.QuotaMode = cfgQuota
		}
		c.Ports.PublicHost = cfgPublicHost
		c.Metrics.Enabled = true
		c.Metrics.RequireAuth = true
		if err := c.Validate(); err != nil {
			return err
		}
		if err := c.Write(configPath); err != nil {
			return err
		}
		fmt.Printf("Wrote %s\n\nToken ID: %s\nToken:    %s\n", configPath, c.TokenID, c.Token)
		return nil
	},
}

func init() {
	f := configureCmd.Flags()
	f.StringVar(&cfgTokenID, "token-id", "", "token ID from FeatherPanel (generated when empty)")
	f.StringVar(&cfgToken, "token", "", "token from FeatherPanel (generated when empty)")
	f.IntVar(&cfgPortStart, "port-start", 0, "first port of the instance pool")
	f.IntVar(&cfgPortEnd, "port-end", 0, "last port of the instance pool")
	f.IntVar(&cfgAPIPort, "api-port", 0, "API listen port")
	f.StringVar(&cfgPublicHost, "public-host", "", "hostname or IP clients connect to")
	f.StringVar(&cfgQuota, "quota-mode", "", "loop, soft or none")
	f.BoolVar(&cfgOverwrite, "overwrite", false, "replace an existing config file")
}
