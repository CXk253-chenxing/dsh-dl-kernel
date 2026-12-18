package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	goed2k "github.com/monkeyWie/goed2k"
)

func download(url, dst string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

func main() {
	settings := goed2k.NewSettings()
	settings.EnableDHT = true
	settings.EnableUPnP = false
	settings.ReconnectToServer = true
	settings.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client := goed2k.NewClient(settings)
	if err := client.Start(); err != nil {
		fmt.Println("start error:", err)
		return
	}
	defer client.Close()
	tmp, _ := os.MkdirTemp("", "ed2kdbg-*")
	metPath := filepath.Join(tmp, "server.met")
	if err := download("https://upd.emule-security.org/server.met", metPath); err == nil {
		_ = client.ConnectServerMet(metPath)
		fmt.Println("server.met loaded")
	} else {
		fmt.Println("server.met err:", err)
	}
	nodesPath := filepath.Join(tmp, "nodes.dat")
	if err := download("https://upd.emule-security.org/nodes.dat", nodesPath); err == nil {
		if err := client.LoadDHTNodesDat(nodesPath); err != nil {
			fmt.Println("LoadDHTNodesDat err:", err)
		}
		fmt.Println("nodes.dat loaded")
	} else {
		fmt.Println("nodes.dat err:", err)
	}
	link := os.Args[1]
	handle, path, err := client.AddLink(link, "/tmp/ed2k-debug-out")
	fmt.Println("AddLink:", "valid=", handle.IsValid(), "path=", path, "err=", err)
	if err != nil {
		return
	}
	deadline := time.Now().Add(90 * time.Second)
	for i := 1; time.Now().Before(deadline); i++ {
		time.Sleep(3 * time.Second)
		st := handle.GetStatus()
		peers := handle.GetPeersInfo()
		dht := client.DHTStatus()
		fmt.Printf("t=%ds state=%v done=%d/%d peers=%d dl=%dB/s up=%dB/s active=%d dht(bs=%v live=%d known=%d)\n",
			i*3, st.State, st.TotalDone, st.TotalWanted, st.NumPeers, st.DownloadRate, st.UploadRate, handle.ActiveConnections(), dht.Bootstrapped, dht.LiveNodes, dht.KnownNodes)
		if len(peers) > 0 {
			for _, p := range peers[:min(3, len(peers))] {
				fmt.Printf("   peer %s src=%d dl=%d up=%d pieces=%d\n", p.Endpoint, p.SourceFlag, p.DownloadSpeed, p.UploadSpeed, p.RemotePieces.Count())
			}
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
