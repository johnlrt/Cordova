package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type devKeysFile struct {
	APIKeyPepper       string `json:"API_KEY_PEPPER"`
	NODE_SECRET_MASTER string `json:"NODE_SECRET_MASTER_KEY"`
	NODE_JWT_PRIVATE   string `json:"NODE_JWT_PRIVATE_KEY"`
}

type wizardOverrides struct {
	Addr         string
	PublicOrigin string
	SnapPath     string
	StaticDir    string
	Pepper       string
	MasterKey    string
	JWTPrivKey   string
}

func isPrivateRFC1918(ip4 net.IP) bool {
	if ip4[0] == 192 && ip4[1] == 168 {
		return true
	}
	if ip4[0] == 10 {
		return true
	}
	if ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 {
		return true
	}
	return false
}

func isIgnoredInterface(name string) bool {
	low := strings.ToLower(name)
	for _, sub := range []string{"loopback", "vethernet", "wsl", "docker", "hyper-v", "vmware", "virtualbox"} {
		if strings.Contains(low, sub) {
			return true
		}
	}
	return false
}

func detectLANIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	var fallback string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isIgnoredInterface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			if isPrivateRFC1918(ip4) {
				return ip4.String()
			}
			if fallback == "" {
				fallback = ip4.String()
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	return "127.0.0.1"
}

func randomHex64() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func loadOrCreateDevKeys(path string) (pepper, masterKey, jwtPrivKey string, created bool, err error) {
	if raw, rErr := os.ReadFile(filepath.Clean(path)); rErr == nil {
		var dk devKeysFile
		if json.Unmarshal(raw, &dk) == nil &&
			len(dk.APIKeyPepper) >= 32 &&
			len(dk.NODE_SECRET_MASTER) >= 32 &&
			len(dk.NODE_JWT_PRIVATE) >= 32 {
			return dk.APIKeyPepper, dk.NODE_SECRET_MASTER, dk.NODE_JWT_PRIVATE, false, nil
		}
	}
	pepper, err = randomHex64()
	if err != nil {
		return "", "", "", false, err
	}
	masterKey, err = randomHex64()
	if err != nil {
		return "", "", "", false, err
	}
	jwtPrivKey, err = randomHex64()
	if err != nil {
		return "", "", "", false, err
	}
	data, err := json.MarshalIndent(devKeysFile{
		APIKeyPepper:       pepper,
		NODE_SECRET_MASTER: masterKey,
		NODE_JWT_PRIVATE:   jwtPrivKey,
	}, "", "  ")
	if err != nil {
		return "", "", "", false, err
	}
	if err := os.WriteFile(filepath.Clean(path), data, 0o600); err != nil {
		return "", "", "", false, err
	}
	return pepper, masterKey, jwtPrivKey, true, nil
}

func tryOpenFirewallPort(port int) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	ruleName := fmt.Sprintf("Cordova Server %d", port)
	netshArgs := fmt.Sprintf(`advfirewall firewall add rule name="%s" dir=in action=allow protocol=TCP localport=%d`, ruleName, port)
	psCmd := fmt.Sprintf(`Start-Process netsh -Verb RunAs -Wait -ArgumentList '%s'`, netshArgs)
	cmd := exec.Command("powershell", "-NoProfile", "-Command", psCmd) // #nosec G204 -- validated integer port only
	return cmd.Run()
}

func baseExeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func promptLine(r *bufio.Reader, prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := r.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && strings.TrimSpace(line) != "" {
			return strings.TrimSpace(line), nil
		}
		if errors.Is(err, io.EOF) {
			return "", errors.New("input stream closed (EOF)")
		}
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func runInteractiveServerWizard() (wizardOverrides, error) {
	return runInteractiveServerWizardWithReader(bufio.NewReader(os.Stdin), baseExeDir())
}

func runInteractiveServerWizardWithReader(r *bufio.Reader, dir string) (wizardOverrides, error) {
	detectedIP := detectLANIP()

	fmt.Println("============================================================")
	fmt.Println("  CORDOVA CONTROL PLANE - INTERACTIVE DEV WIZARD")
	fmt.Println("============================================================")
	fmt.Println("This dev mode uses in-memory storage and MockWallet (no Redis/Kafka/XMR).")
	fmt.Println()

	ip, err := promptLine(r, fmt.Sprintf("1) Listen/public IP [Enter = %s]: ", detectedIP))
	if err != nil {
		return wizardOverrides{}, err
	}
	if ip == "" {
		ip = detectedIP
	}

	port := 8443
	for {
		rawPort, err := promptLine(r, "2) Server port [Enter = 8443]: ")
		if err != nil {
			return wizardOverrides{}, err
		}
		if rawPort == "" {
			break
		}
		p, err := strconv.Atoi(rawPort)
		if err == nil && p >= 1 && p <= 65535 {
			port = p
			break
		}
		fmt.Println("   [!] Enter a port number between 1 and 65535 (or press Enter for 8443).")
	}

	if runtime.GOOS == "windows" {
		ansRaw, err := promptLine(r, fmt.Sprintf("3) Open TCP port %d in Windows Firewall? [y/N]: ", port))
		if err != nil {
			return wizardOverrides{}, err
		}
		ans := strings.ToLower(ansRaw)
		if ans == "y" || ans == "yes" {
			if err := tryOpenFirewallPort(port); err != nil {
				fmt.Printf("   [!] Failed to add firewall rule (%v). Open TCP port %d manually if needed.\n", err, port)
			} else {
				fmt.Printf("   [OK] Firewall rule added for port %d.\n", port)
			}
		}
	}

	keysPath := filepath.Join(dir, ".dev-keys.json")
	snapPath := filepath.Join(dir, ".local-state.json")
	pepper, masterKey, jwtPrivKey, created, err := loadOrCreateDevKeys(keysPath)
	if err != nil {
		return wizardOverrides{}, fmt.Errorf("failed to persist dev keys at %s: %w", keysPath, err)
	}
	if created {
		fmt.Printf("[OK] Generated dev keys: %s\n", keysPath)
	} else {
		fmt.Printf("[OK] Loaded existing dev keys: %s\n", keysPath)
	}

	origin := "http://" + net.JoinHostPort(ip, strconv.Itoa(port))
	addr := net.JoinHostPort("0.0.0.0", strconv.Itoa(port))
	if ip == "127.0.0.1" {
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	}

	fmt.Println()
	fmt.Println("============================================================")
	fmt.Println("  DEV SERVER READY")
	fmt.Printf("  Origin:  %s\n", origin)
	fmt.Println("  Press Ctrl+C to stop.")
	fmt.Println("============================================================")
	fmt.Println()

	return wizardOverrides{
		Addr:         addr,
		PublicOrigin: origin,
		SnapPath:     snapPath,
		StaticDir:    "",
		Pepper:       pepper,
		MasterKey:    masterKey,
		JWTPrivKey:   jwtPrivKey,
	}, nil
}

func waitEnterOnExit(interactive bool) {
	if !interactive || !isStdinTerminal() {
		return
	}
	fmt.Print("\nPress Enter to exit...")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
