//go:build (windows && !legacy_win7) || darwin

package main

import (
	"fmt"
	"io"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
)

// h264EncodeArgs are the encoder settings shared by every platform's capture command.
//
// slices=1 and sliced-threads=0 matter more than they look: "-tune zerolatency" turns on
// sliced threading, which cuts every picture into one slice per CPU thread. Each slice is its
// own NAL unit, and a frame sent as eight separate samples reaches the browser as eight
// "frames" of which only the first strip can be decoded - the rest of the picture smears.
// One slice per picture keeps one NAL per frame, which is what pumpH264Frames relies on.
//
// repeat-headers=1 puts the SPS/PPS in front of every keyframe, so a viewer that joins after
// the encoder has started still gets them at the next keyframe (two seconds at most).
// maxrate bounds a full-screen redraw so it cannot flood a slow link.
func h264EncodeArgs() []string {
	return []string{
		"-vcodec", "libx264",
		"-preset", "ultrafast",
		"-tune", "zerolatency",
		"-pix_fmt", "yuv420p",
		"-profile:v", "baseline",
		"-threads", "1",
		"-maxrate", "6M",
		"-bufsize", "6M",
		"-x264-params", fmt.Sprintf("keyint=%d:scenecut=0:sliced-threads=0:slices=1:repeat-headers=1", captureFrameRate*2),
		"-f", "h264",
		"-",
	}
}

var annexBStartCode = []byte{0, 0, 0, 1}

// pumpH264Frames reads the encoder's Annex-B stream and writes one sample per picture.
// Parameter sets and SEI travel in the same sample as the picture they precede, so the RTP
// timestamp only advances once per frame. Returns when the encoder exits or the track closes.
func pumpH264Frames(stdout io.Reader, track *webrtc.TrackLocalStaticSample) {
	reader, err := h264reader.NewReader(stdout)
	if err != nil {
		remoteSupportLog("h264reader init failed: %v", err)
		return
	}
	frameDuration := time.Second / captureFrameRate
	frame := make([]byte, 0, 256*1024)
	for {
		nal, err := reader.NextNAL()
		if err != nil {
			return // encoder exited or pipe closed - stopLiveSession already tore this down
		}
		frame = append(frame, annexBStartCode...)
		frame = append(frame, nal.Data...)
		isPicture := nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr ||
			nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr
		if !isPicture {
			continue
		}
		if writeErr := track.WriteSample(media.Sample{Data: frame, Duration: frameDuration}); writeErr != nil {
			return
		}
		frame = frame[:0]
	}
}

// watchPeerConnection records connection state changes in remote-support.log and tells the
// admin when the connection could not be made, instead of leaving "Connecting..." on screen.
func watchPeerConnection(cfg *ChatConfig, sessionID int, pc *webrtc.PeerConnection) {
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		remoteSupportLog("session %d connection state: %s", sessionID, state.String())
		if state == webrtc.PeerConnectionStateFailed {
			reportRemoteSupportError(cfg, sessionID,
				"The PC could not open a direct connection to your browser. This usually means a firewall between the two networks is blocking it.")
		}
	})
}
