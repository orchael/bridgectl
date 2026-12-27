package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/orchael/bridgectl/internal/localserver"
	"github.com/orchael/bridgectl/internal/webaccess"
)

func newWebCmd() *cobra.Command {
	var port int
	var app string
	cmd := &cobra.Command{Use: "web", Short: "Manage local browser access to sessions"}
	cmd.PersistentFlags().IntVar(&port, "port", webaccess.DefaultPort, "loopback HTTP port")
	cmd.PersistentPreRunE = func(*cobra.Command, []string) error {
		if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
			return errors.New("browser app management is supported on Linux and macOS")
		}
		if port < 1024 || port > 65535 {
			return fmt.Errorf("web port must be between 1024 and 65535")
		}
		return nil
	}
	start := &cobra.Command{
		Use: "start", Short: "Start the browser app in the background", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			password, err := webControl(port, "status")
			if err == nil {
				printWebAccess(cmd.OutOrStdout(), port, password)
				return nil
			}
			if !webControlUnavailable(err) {
				return err
			}
			password, err = startWebApp(app, port)
			if err != nil {
				return err
			}
			printWebAccess(cmd.OutOrStdout(), port, password)
			return nil
		},
	}
	start.Flags().StringVar(&app, "app-dir", "examples/web", "directory containing the built web binary and ui/dist")
	status := &cobra.Command{
		Use: "status", Short: "Show the browser URL and password", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			password, err := webControl(port, "status")
			if webControlUnavailable(err) {
				fmt.Fprintln(cmd.OutOrStdout(), "Browser app is stopped.")
				return nil
			}
			if err != nil {
				return err
			}
			printWebAccess(cmd.OutOrStdout(), port, password)
			return nil
		},
	}
	stop := &cobra.Command{
		Use: "stop", Short: "Stop the browser app", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := webControl(port, "stop")
			if err != nil && !webControlUnavailable(err) {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Browser app is stopped.")
			return nil
		},
	}
	cmd.AddCommand(start, status, stop)
	return cmd
}

func printWebAccess(out io.Writer, port int, password string) {
	fmt.Fprintf(out, "Open http://%s\nUsername: bridgectl\nPassword: %s\n", webaccess.Address(port), password)
}

func webControl(port int, action string) (string, error) {
	stateDir := localserver.StateDir()
	if err := webaccess.CheckDirectory(webaccess.Directory(stateDir, port)); err != nil {
		return "", err
	}
	conn, err := net.DialTimeout("unix", webaccess.ControlAddress(stateDir, port), time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return "", err
	}
	if _, err := fmt.Fprintln(conn, action); err != nil {
		return "", err
	}
	reply, err := bufio.NewReader(io.LimitReader(conn, 256)).ReadString('\n')
	return strings.TrimSpace(reply), err
}

func startWebApp(app string, port int) (string, error) {
	dir, err := filepath.Abs(app)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dir, "ui", "dist", "index.html")); err != nil {
		return "", fmt.Errorf("browser assets unavailable in %s (run make web-build first): %w", dir, err)
	}
	baseDir, err := filepath.Abs(localserver.StateDir())
	if err != nil {
		return "", err
	}
	stateDir := webaccess.Directory(baseDir, port)
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return "", err
	}
	if err := webaccess.CheckDirectory(stateDir); err != nil {
		return "", err
	}
	logPath := filepath.Join(stateDir, "web.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer log.Close()

	child := exec.Command(filepath.Join(dir, "web"), "--managed", "--port", fmt.Sprint(port), "--vite-port", "0")
	child.Dir = dir
	child.Env = append(child.Environ(), "BRIDGECTL_STATE_DIR="+baseDir)
	child.Stderr = log
	detachWebProcess(child)
	ready, err := child.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := child.Start(); err != nil {
		return "", fmt.Errorf("launch browser app (run make web-build first): %w", err)
	}
	started := make(chan error, 1)
	go func() {
		_, err := bufio.NewReader(io.LimitReader(ready, 256)).ReadString('\n')
		started <- err
	}()
	select {
	case err = <-started:
	case <-time.After(5 * time.Second):
		err = errors.New("startup timed out")
	}
	if err != nil {
		_ = child.Process.Kill()
		_ = child.Wait()
		return "", fmt.Errorf("browser app failed to start on %s, see %s: %w", webaccess.Address(port), logPath, err)
	}
	defer child.Process.Release()
	defer ready.Close()
	return webControl(port, "status")
}
