package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type repositorySecrets struct {
	Directory string   `json:"directory"`
	Names     []string `json:"names"`
	Region    string   `json:"region"`
	Profile   string   `json:"profile"`
}

func newConfigureCmd() *cobra.Command {
	var names []string
	var region, profile string
	cmd := &cobra.Command{
		Use: "configure [directory]", Short: "Guide repository secret setup for bridgectl <directory>",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) > 0 {
				dir = args[0]
			}
			if len(names) == 0 {
				reader := bufio.NewReader(cmd.InOrStdin())
				if _, err := fmt.Fprint(cmd.ErrOrStderr(), "AWS Secrets Manager name (no value): "); err != nil {
					return err
				}
				line, err := reader.ReadString('\n')
				if err != nil && err != io.EOF {
					return err
				}
				if strings.TrimSpace(line) == "" {
					return fmt.Errorf("secret name is required")
				}
				names = []string{strings.TrimSpace(line)}
				if region == "" {
					if _, err := fmt.Fprint(cmd.ErrOrStderr(), "AWS region (blank uses AWS default): "); err != nil {
						return err
					}
					line, err = reader.ReadString('\n')
					if err != nil && err != io.EOF {
						return err
					}
					region = strings.TrimSpace(line)
				}
				if profile == "" {
					if _, err := fmt.Fprint(cmd.ErrOrStderr(), "AWS profile (blank uses current identity): "); err != nil {
						return err
					}
					line, err = reader.ReadString('\n')
					if err != nil && err != io.EOF {
						return err
					}
					profile = strings.TrimSpace(line)
				}
			}
			path, err := writeRepositorySecrets(repositorySecrets{Directory: dir, Names: names, Region: region, Profile: profile})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Configured %s\nRun: bridgectl %s\n", path, dir)
			return err
		},
	}
	cmd.Flags().StringSliceVar(&names, "secret", nil, "AWS Secrets Manager name (repeatable)")
	cmd.Flags().StringVar(&region, "region", "", "AWS region")
	cmd.Flags().StringVar(&profile, "profile", "", "AWS profile")
	return cmd
}

func writeRepositorySecrets(input repositorySecrets) (string, error) {
	if strings.TrimSpace(input.Directory) == "" {
		return "", fmt.Errorf("directory is required")
	}
	if len(input.Names) == 0 {
		return "", fmt.Errorf("at least one secret name is required")
	}
	for _, name := range input.Names {
		if strings.TrimSpace(name) != name || name == "" || strings.ContainsAny(name, "\r\n\x00") {
			return "", fmt.Errorf("invalid secret name")
		}
	}
	for _, value := range []string{input.Region, input.Profile} {
		if strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") {
			return "", fmt.Errorf("region and profile must be single-line values")
		}
	}
	dir, err := filepath.Abs(input.Directory)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	path := filepath.Join(dir, ".env-secrets.yaml")
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("refusing symlinked repository config %s", path)
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	root := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := yaml.Unmarshal(data, &root); err != nil {
			return "", fmt.Errorf("parse %s: %w", path, err)
		}
		if root == nil {
			root = map[string]any{}
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	root["provider"] = "aws"
	secrets := make([]map[string]string, 0, len(input.Names))
	for _, name := range input.Names {
		secrets = append(secrets, map[string]string{"name": name})
	}
	root["secrets"] = secrets
	if input.Region != "" {
		root["region"] = input.Region
	} else {
		delete(root, "region")
	}
	if input.Profile != "" {
		root["profile"] = input.Profile
	} else {
		delete(root, "profile")
	}
	data, err := yaml.Marshal(root)
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".env-secrets-*.tmp")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

func newSetupMCPCmd() *cobra.Command {
	return &cobra.Command{Use: "setup-mcp", Short: "Serve repository setup tools over MCP stdio", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return serveSetupMCP(cmd.InOrStdin(), cmd.OutOrStdout()) },
	}
}

func serveSetupMCP(in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		if len(req.ID) == 0 {
			continue
		}
		var result any
		var rpcErr any
		if req.JSONRPC != "2.0" || req.Method == "" {
			rpcErr = map[string]any{"code": -32600, "message": "invalid request"}
		} else {
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "bridgectl-setup", "version": version}}
			case "ping":
				result = map[string]any{}
			case "tools/list":
				result = map[string]any{"tools": []any{map[string]any{"name": "configure_repository", "description": "Configure per-repository AWS secret names for bridgectl <directory>; never supply secret values", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"directory": map[string]string{"type": "string"}, "names": map[string]any{"type": "array", "items": map[string]string{"type": "string"}}, "region": map[string]string{"type": "string"}, "profile": map[string]string{"type": "string"}}, "required": []string{"directory", "names"}}}}}
			case "tools/call":
				var call struct {
					Name      string            `json:"name"`
					Arguments repositorySecrets `json:"arguments"`
				}
				if err := json.Unmarshal(req.Params, &call); err != nil || call.Name != "configure_repository" {
					rpcErr = map[string]any{"code": -32602, "message": "invalid tool call"}
					break
				}
				path, err := writeRepositorySecrets(call.Arguments)
				if err != nil {
					result = map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}}
				} else {
					result = map[string]any{"content": []any{map[string]string{"type": "text", "text": "Configured " + path + ". Run bridgectl " + call.Arguments.Directory}}}
				}
			default:
				rpcErr = map[string]any{"code": -32601, "message": "method not found"}
			}
		}
		response := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rpcErr != nil {
			response["error"] = rpcErr
		} else {
			response["result"] = result
		}
		if err := enc.Encode(response); err != nil {
			return err
		}
	}
	return scanner.Err()
}
