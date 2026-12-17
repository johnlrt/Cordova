package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

func promptLine(r *bufio.Reader, prompt string) string {
	fmt.Print(prompt)
	line, _ := r.ReadString('\n')
	return strings.TrimSpace(line)
}

func runInteractiveServerWizard() (wizardOverrides, error) {
	r := bufio.NewReader(os.Stdin)
	detectedIP := detectLANIP()

	fmt.Println("============================================================")
	fmt.Println("  CORDOVA — ПК-1 (СЕРВЕР) — ПРОСТОЙ ЗАПУСК")
	fmt.Println("============================================================")
	fmt.Println("Этот сервер принимает запросы от ПК-3 и соединяет с ПК-2.")
	fmt.Println("Docker, Redis, Kafka и реальная криптовалюта НЕ нужны.")
	fmt.Println()

	ip := promptLine(r, fmt.Sprintf("1) IP этого ПК для сети [Enter = %s]: ", detectedIP))
	if ip == "" {
		ip = detectedIP
	}

	port := 8443
	for {
		rawPort := promptLine(r, "2) Порт сервера [Enter = 8443]: ")
		if rawPort == "" {
			break
		}
		p, err := strconv.Atoi(rawPort)
		if err == nil && p >= 1 && p <= 65535 {
			port = p
			break
		}
		fmt.Println("   [!] Введите число от 1 до 65535 (или просто нажмите Enter для 8443).")
	}

	if runtime.GOOS == "windows" {
		ans := strings.ToLower(promptLine(r, fmt.Sprintf("3) Открыть порт %d в брандмауэре Windows? [y/N] (появится окно прав Администратора; нужно 1 раз): ", port)))
		if ans == "y" || ans == "yes" || ans == "д" || ans == "да" {
			if err := tryOpenFirewallPort(port); err != nil {
				fmt.Printf("   [!] Не удалось автоматически открыть порт (%v). При проблемах с сетью откройте TCP порт %d вручную.\n", err, port)
			} else {
				fmt.Printf("   [OK] Правило брандмауэра для порта %d добавлено.\n", port)
			}
		}
	}

	dir := baseExeDir()
	keysPath := filepath.Join(dir, ".dev-keys.json")
	snapPath := filepath.Join(dir, ".local-state.json")
	pepper, masterKey, jwtPrivKey, created, err := loadOrCreateDevKeys(keysPath)
	if err != nil {
		return wizardOverrides{}, fmt.Errorf("не удалось сохранить dev-ключи в %s: %w", keysPath, err)
	}
	if created {
		fmt.Printf("[OK] Созданы постоянные dev-ключи: %s\n", keysPath)
	} else {
		fmt.Printf("[OK] Загружены сохранённые dev-ключи: %s\n", keysPath)
	}

	origin := fmt.Sprintf("http://%s:%d", ip, port)
	addr := fmt.Sprintf("0.0.0.0:%d", port)
	if ip == "127.0.0.1" {
		addr = fmt.Sprintf("127.0.0.1:%d", port)
	}

	fmt.Println()
	fmt.Println("============================================================")
	fmt.Println("  СЕРВЕР ГОТОВ К РАБОТЕ!")
	fmt.Printf("  Адрес для ПК-2 и ПК-3:  %s\n", origin)
	fmt.Println("  Не закрывайте это окно, пока идёт проверка.")
	fmt.Println("  Для остановки нажмите Ctrl+C.")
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
	if !interactive {
		return
	}
	fmt.Print("\nНажмите Enter, чтобы закрыть окно...")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
