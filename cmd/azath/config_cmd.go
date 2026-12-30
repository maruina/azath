package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/maruina/azath/internal/config"
	"github.com/spf13/cobra"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Configuration management commands",
	}
	cmd.AddCommand(newConfigValidateCmd())
	cmd.AddCommand(newConfigNewDeviceCmd())
	cmd.AddCommand(newConfigDisableDeviceCmd())
	cmd.AddCommand(newConfigEnableDeviceCmd())
	return cmd
}

func newConfigValidateCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "validate <path>",
		Short: "Validate a server or client config file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigValidate(cmd.OutOrStdout(), args[0], jsonOutput)
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output result in JSON format")
	return cmd
}

func runConfigValidate(out io.Writer, path string, jsonOutput bool) error {
	cfg, err := config.Load(path)
	if err == nil {
		if _, valErr := config.Validate(cfg); valErr != nil {
			writeValidateError(out, jsonOutput, valErr)
			return fmt.Errorf("config validation failed: %w", valErr)
		}
		return writeValidateSuccess(out, jsonOutput, "server")
	}

	clientCfg, clientErr := config.LoadClientConfig(path)
	if clientErr == nil {
		if _, poolErr := resolveCAPool(clientCfg); poolErr != nil {
			writeValidateError(out, jsonOutput, poolErr)
			return fmt.Errorf("config validation failed: %w", poolErr)
		}
		return writeValidateSuccess(out, jsonOutput, "client")
	}

	// If the file parsed as a client YAML schema and failed client
	// validation, surface clientErr instead of the server unknown-field error.
	if !strings.Contains(clientErr.Error(), "reading config:") && !strings.Contains(clientErr.Error(), "parsing config:") {
		writeValidateError(out, jsonOutput, clientErr)
		return fmt.Errorf("config validation failed: %w", clientErr)
	}

	writeValidateError(out, jsonOutput, err)
	return fmt.Errorf("loading config: %w", err)
}

func writeValidateSuccess(out io.Writer, jsonOutput bool, cfgType string) error {
	if jsonOutput {
		if err := json.NewEncoder(out).Encode(map[string]any{"valid": true, "type": cfgType}); err != nil {
			return fmt.Errorf("writing json output: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintln(out, "config is valid"); err != nil {
		return fmt.Errorf("writing output: %w", err)
	}
	return nil
}

func writeValidateError(out io.Writer, jsonOutput bool, err error) {
	if jsonOutput {
		_ = json.NewEncoder(out).Encode(map[string]any{"valid": false, "error": err.Error()})
	}
}
