//go:build ignore

// Copyright 2026 workturnedplay
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Makes rsrc_windows_amd64.syso (the icon and the application manifest), which "go build" links into the .exe by
// itself just because it lies in this folder. Go has no other way to embed those.
// Run it (via regen_syso.bat) before building: once if the .syso is missing, and again whenever winbollocks.png or
// this file changes, or github.com/tc-hib/winres gets updated.

package main

import (
	"fmt"
	"image"
	_ "image/png" // register PNG decoder
	"os"

	"github.com/tc-hib/winres"
)

func main() {
	rs := winres.ResourceSet{}
	const fname = "winbollocks"
	// 1. Open your source PNG file
	pngFile, err := os.Open(fname + ".png")
	if err != nil {
		fmt.Printf("Error opening %s.png: %v\n", fname, err)
		os.Exit(1)
	}
	defer pngFile.Close()

	img, _, err := image.Decode(pngFile)
	if err != nil {
		fmt.Printf("Error decoding PNG: %v\n", err)
		os.Exit(1)
	}

	// 2. Convert PNG into a multi-resolution winres.Icon group
	icon, err := winres.NewIconFromResizedImage(img, nil)
	if err != nil {
		fmt.Printf("Error creating icon group: %v\n", err)
		os.Exit(1)
	}

	// 3. Save the generated multi-resolution icon to app.ico on disk
	icoFile, err := os.Create(fname + ".ico")
	if err != nil {
		fmt.Printf("Error creating %s.ico: %v\n", fname, err)
		os.Exit(1)
	}
	if err := icon.SaveICO(icoFile); err != nil {
		icoFile.Close()
		fmt.Printf("Error writing %s: %v\n", icoFile.Name(), err)
		os.Exit(1)
	}
	if err := icoFile.Close(); err != nil {
		fmt.Printf("Error closing %s: %v\n", icoFile.Name(), err)
		os.Exit(1)
	}
	fmt.Printf("Successfully saved %s to disk.\n", icoFile.Name())

	// 4. Set the icon as Resource ID 1 (Standard executable icon ID)
	if err := rs.SetIcon(winres.ID(1), icon); err != nil {
		fmt.Printf("Error setting icon resource: %v\n", err)
		os.Exit(1)
	}

	// 4b. Embed a manifest: common controls v6 (themed checkboxes/buttons of the settings window), Windows 10+
	// compatibility, per-monitor v2 DPI awareness (InitDPIAwareness copes with it being set already) and no elevation request.
	rs.SetManifest(winres.AppManifest{
		Identity: winres.AssemblyIdentity{
			Name:    "workturnedplay.winbollocks",
			Version: [4]uint16{1, 0, 0, 0},
		},
		Description:         "winbollocks",
		Compatibility:       winres.Win10AndAbove,
		ExecutionLevel:      winres.AsInvoker,
		DPIAwareness:        winres.DPIPerMonitorV2,
		UIAccess:            false,
		UseCommonControlsV6: true,
	})

	// 5. Write out the COFF object file for x64 Windows
	const sysoName = "rsrc_windows_amd64.syso"
	sysoFile, err := os.Create(sysoName)
	if err != nil {
		fmt.Printf("Error creating .syso file %s, err: %v\n", sysoName, err)
		os.Exit(1)
	}
	if err := rs.WriteObject(sysoFile, winres.ArchAMD64); err != nil {
		sysoFile.Close()
		fmt.Printf("Error writing object %s: %v\n", sysoName, err)
		os.Exit(1)
	}
	if err := sysoFile.Close(); err != nil {
		fmt.Printf("Error closing %s: %v\n", sysoName, err)
		os.Exit(1)
	}

	fmt.Printf("Successfully generated %s\n", sysoName)
}
