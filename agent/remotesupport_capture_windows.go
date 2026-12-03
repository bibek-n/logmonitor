//go:build windows && !legacy_win7

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pion/webrtc/v4"
)

const captureFrameRate = 15

var (
	currentLive   *liveSession
	currentLiveMu sync.Mutex
)

type liveSession struct {
	pc        *webrtc.PeerConnection
	ffmpegCmd *exec.Cmd
	stopPoll  chan struct{}
}

// managedFfmpegPaths are the places this agent keeps its own copy of ffmpeg.exe when the PC
// has none: the shared agent data folder first, the user's own profile as a fallback for a PC
// where a standard user cannot write to ProgramData.
func managedFfmpegPaths() []string {
	var paths []string
	root := os.Getenv("ProgramData")
	if root == "" {
		root = `C:\ProgramData`
	}
	paths = append(paths, filepath.Join(root, "LogMonitorAgent", "ffmpeg.exe"))
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		paths = append(paths, filepath.Join(local, "LogMonitorAgent", "ffmpeg.exe"))
	}
	return paths
}

// ffmpegPath looks in PATH first, then next to this running executable, then in the agent's
// own managed locations (see ensureFfmpeg, which fills those from the LogMonitor server).
func ffmpegPath() (string, error) {
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p, nil
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "ffmpeg.exe")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate, nil
		}
	}
	for _, candidate := range managedFfmpegPaths() {
		if info, statErr := os.Stat(candidate); statErr == nil && info.Size() > 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("ffmpeg.exe is not installed on this PC")
}

var ffmpegDownloadMu sync.Mutex

// ensureFfmpeg returns a usable ffmpeg.exe, downloading it from the LogMonitor server when the
// PC has none. No employee PC ships with ffmpeg, so without this a session could only ever
// start on a machine where someone had installed it by hand. The download uses the same
// low-privilege ChatToken as every other Remote Support call, is checked against the SHA-256
// the server states, and is only moved into place once that check passes.
func ensureFfmpeg(cfg *ChatConfig) (string, error) {
	if p, err := ffmpegPath(); err == nil {
		return p, nil
	}

	ffmpegDownloadMu.Lock()
	defer ffmpegDownloadMu.Unlock()
	if p, err := ffmpegPath(); err == nil {
		return p, nil // another caller finished the download while this one waited
	}

	var lastErr error
	for _, target := range managedFfmpegPaths() {
		if err := downloadFfmpeg(cfg, target); err != nil {
			lastErr = err
			if strings.HasPrefix(err.Error(), "server:") {
				break // the server has nothing to give; another folder will not change that
			}
			continue
		}
		remoteSupportLog("downloaded ffmpeg to %s", target)
		return target, nil
	}
	return "", fmt.Errorf("ffmpeg.exe is not installed on this PC and could not be downloaded (%v)", lastErr)
}

func downloadFfmpeg(cfg *ChatConfig, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	u := fmt.Sprintf("%s/api/agent/remote-support/chat/ffmpeg?deviceId=%s&token=%s&os=windows",
		cfg.ServerURL, url.QueryEscape(cfg.DeviceID), url.QueryEscape(cfg.ChatToken))
	// Roughly 100 MB: far beyond the 10-second budget of the shared polling client.
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	wantSum := strings.ToLower(resp.Header.Get("X-Content-Sha256"))
	if resp.StatusCode != http.StatusOK || wantSum == "" {
		return fmt.Errorf("server: ffmpeg is not available for download (HTTP %d)", resp.StatusCode)
	}

	tmp := target + ".download"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, hash), resp.Body)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != wantSum {
		_ = os.Remove(tmp)
		return fmt.Errorf("downloaded ffmpeg failed its checksum")
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// prepareRemoteSupport fetches ffmpeg ahead of the first request, so an employee's first
// session does not have to wait for the download. Delayed so it never competes with logon.
func prepareRemoteSupport(cfg *ChatConfig) {
	time.Sleep(2 * time.Minute)
	if _, err := ensureFfmpeg(cfg); err != nil {
		remoteSupportLog("ffmpeg is not ready yet: %v", err)
	}
}

const createNoWindow = 0x08000000

// startFfmpegCapture shells out to ffmpeg's gdigrab input (screen capture requires no
// additional Windows APIs/permissions beyond what the logged-in user already has) and encodes
// straight to a low-latency H.264 Annex-B elementary stream on stdout - see h264EncodeArgs for
// the encoder settings and why each frame must stay a single slice.
func startFfmpegCapture(cfg *ChatConfig, sessionID int, track *webrtc.TrackLocalStaticSample) (*exec.Cmd, error) {
	ffmpeg, err := ensureFfmpeg(cfg)
	if err != nil {
		return nil, err
	}

	args := append([]string{
		"-loglevel", "error",
		"-f", "gdigrab",
		"-framerate", fmt.Sprintf("%d", captureFrameRate),
		"-i", "desktop",
	}, h264EncodeArgs()...)
	cmd := exec.Command(ffmpeg, args...)
	// The tray has no console of its own; without this, ffmpeg would open a visible one on
	// the employee's desktop for the length of the session.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	go func() {
		pumpH264Frames(stdout, track)
		// Reaching here means ffmpeg stopped. A normal stop (stopLiveSession killed it) leaves
		// nothing on stderr; anything else is the reason the picture went away.
		_ = cmd.Wait()
		if reason := strings.TrimSpace(stderr.String()); reason != "" {
			if len(reason) > 400 {
				reason = reason[len(reason)-400:]
			}
			remoteSupportLog("ffmpeg stopped for session %d: %s", sessionID, reason)
			reportRemoteSupportError(cfg, sessionID, "Screen capture stopped on the PC: "+reason)
		}
	}()

	return cmd, nil
}

func toPionICEServers(servers []iceServer) []webrtc.ICEServer {
	out := make([]webrtc.ICEServer, 0, len(servers))
	for _, s := range servers {
		out = append(out, webrtc.ICEServer{
			URLs:       []string(s.URLs),
			Username:   s.Username,
			Credential: s.Credential,
		})
	}
	return out
}

// startLiveSession builds the pion PeerConnection as the OFFERER (per the Phase 1 sequence
// diagram: the agent initiates once it sees Active, the admin console answers) and uses
// vanilla/non-trickle ICE - it waits for gathering to complete and sends one offer with every
// local candidate already embedded, then expects exactly one "answer" message back. This keeps
// the signaling protocol over this app's HTTP long-poll relay to the bare minimum (one message
// each way) rather than needing a steady trickle of individual ice-candidate messages in both
// directions, which is fine because ICE gathering here typically completes in well under a
// second (Phase 5's coturn TURN server is always available as a fallback candidate).
func startLiveSession(cfg *ChatConfig, session *remoteSessionInfo) error {
	currentLiveMu.Lock()
	defer currentLiveMu.Unlock()

	if currentLive != nil {
		return fmt.Errorf("a live session is already running")
	}

	mediaEngine := &webrtc.MediaEngine{}
	if err := mediaEngine.RegisterDefaultCodecs(); err != nil {
		return err
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(mediaEngine))

	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: toPionICEServers(session.IceServers)})
	if err != nil {
		return err
	}

	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264},
		"screen", "logmonitor-remote-support",
	)
	if err != nil {
		_ = pc.Close()
		return err
	}
	rtpSender, err := pc.AddTrack(videoTrack)
	if err != nil {
		_ = pc.Close()
		return err
	}
	// RTCP must be drained or the sender's internal buffers stall the track.
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, rtcpErr := rtpSender.Read(buf); rtcpErr != nil {
				return
			}
		}
	}()

	permissionsGranted := session.PermissionsGranted
	dataChannel, err := pc.CreateDataChannel("input", nil)
	if err != nil {
		_ = pc.Close()
		return err
	}
	dataChannel.OnMessage(func(msg webrtc.DataChannelMessage) {
		handleRemoteInput(msg.Data, permissionsGranted)
	})

	watchPeerConnection(cfg, session.SessionID, pc)

	ffmpegCmd, err := startFfmpegCapture(cfg, session.SessionID, videoTrack)
	if err != nil {
		_ = pc.Close()
		return err
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		killFfmpeg(ffmpegCmd)
		_ = pc.Close()
		return err
	}
	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		killFfmpeg(ffmpegCmd)
		_ = pc.Close()
		return err
	}
	<-gatherComplete

	local := pc.LocalDescription()
	if local == nil {
		killFfmpeg(ffmpegCmd)
		_ = pc.Close()
		return fmt.Errorf("no local description after ICE gathering")
	}
	if err := postSignal(cfg, session.SessionID, "offer", local.SDP); err != nil {
		killFfmpeg(ffmpegCmd)
		_ = pc.Close()
		return err
	}

	stopPoll := make(chan struct{})
	go signalPollLoop(cfg, session.SessionID, pc, stopPoll)

	currentLive = &liveSession{pc: pc, ffmpegCmd: ffmpegCmd, stopPoll: stopPoll}
	remoteSupportLog("started live session %d", session.SessionID)
	return nil
}

// signalPollLoop delivers the single expected "answer" and applies any ice-candidate messages
// that arrive after (harmless if none ever do, since vanilla ICE already embedded every
// candidate this side gathered before sending the offer).
func signalPollLoop(cfg *ChatConfig, sessionID int, pc *webrtc.PeerConnection, stop chan struct{}) {
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	answered := false
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			messages, err := pollSignal(cfg, sessionID)
			if err != nil {
				continue
			}
			for _, m := range messages {
				switch m.MessageType {
				case "answer":
					if answered {
						continue
					}
					if setErr := pc.SetRemoteDescription(webrtc.SessionDescription{
						Type: webrtc.SDPTypeAnswer, SDP: m.Payload,
					}); setErr != nil {
						remoteSupportLog("failed to set remote description for session %d: %v", sessionID, setErr)
						continue
					}
					answered = true
				case "ice-candidate":
					var candidate webrtc.ICECandidateInit
					if jsonErr := json.Unmarshal([]byte(m.Payload), &candidate); jsonErr == nil {
						_ = pc.AddICECandidate(candidate)
					}
				}
			}
		}
	}
}

func killFfmpeg(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func stopLiveSession() {
	currentLiveMu.Lock()
	defer currentLiveMu.Unlock()
	if currentLive == nil {
		return
	}
	close(currentLive.stopPoll)
	killFfmpeg(currentLive.ffmpegCmd)
	_ = currentLive.pc.Close()
	remoteSupportLog("stopped live session")
	currentLive = nil
}
