package main

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"

	"edufine-10mb/internal/updater"
)

// GetAppVersion returns the current semantic version of the application.
func (a *App) GetAppVersion() string {
	return a.version
}

// CheckForUpdate queries GitHub Releases for a newer Windows release of EduPDF.
func (a *App) CheckForUpdate() (*updater.UpdateInfo, error) {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	info, err := updater.New(a.version).Check(ctx)
	if err != nil {
		return nil, err
	}

	a.updateMu.Lock()
	a.latestUpdate = info
	a.updateMu.Unlock()

	return info, nil
}

// ApplyUpdate downloads, verifies, and swaps the current executable, then quits to restart.
func (a *App) ApplyUpdate() error {
	a.updateMu.Lock()
	if a.isUpdating {
		a.updateMu.Unlock()
		return fmt.Errorf("이미 업데이트가 진행 중입니다")
	}
	a.isUpdating = true
	info := a.latestUpdate
	a.updateMu.Unlock()

	succeeded := false
	defer func() {
		if !succeeded {
			a.updateMu.Lock()
			a.isUpdating = false
			a.updateMu.Unlock()
		}
	}()

	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	u := updater.New(a.version)
	if info == nil {
		checked, err := u.Check(ctx)
		if err != nil {
			return err
		}
		info = checked
		a.updateMu.Lock()
		a.latestUpdate = info
		a.updateMu.Unlock()
	}

	if !info.Available || info.AssetURL == "" {
		return fmt.Errorf("적용할 새 업데이트가 없습니다")
	}

	exePath, err := updater.ResolveExecutablePath("")
	if err != nil {
		return fmt.Errorf("실행 파일 경로를 확인할 수 없습니다: %w", err)
	}

	err = u.DownloadAndReplace(ctx, info, exePath, func(p updater.Progress) {
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "update-progress", p)
		}
	})
	if err != nil {
		return err
	}

	a.updateMu.Lock()
	a.pendingRestartExe = exePath
	a.updateMu.Unlock()
	succeeded = true

	go func() {
		time.Sleep(200 * time.Millisecond)
		if a.ctx != nil {
			runtime.Quit(a.ctx)
		}
	}()

	return nil
}

// LaunchPendingUpdate starts the newly installed executable after Wails shuts down cleanly.
func (a *App) LaunchPendingUpdate() {
	a.updateMu.Lock()
	exePath := a.pendingRestartExe
	a.pendingRestartExe = ""
	a.updateMu.Unlock()

	if exePath == "" {
		return
	}

	cmd := exec.Command(exePath)
	_ = cmd.Start()
}
