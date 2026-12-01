//go:build windows && amd64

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

package wincoe

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrDeviceNotFound is wrapped by RestartDevice when no present device has the requested instance ID.
var ErrDeviceNotFound = errors.New("device not found among the present devices")

const (
	// maxDeviceEnumEntries bounds every SetupDi device enumeration loop so a misbehaving API can never spin forever.
	maxDeviceEnumEntries = 100_000

	// deviceInstanceIDBufferUnits is in uint16 units; MAX_DEVICE_ID_LEN is 200 so this is plenty.
	deviceInstanceIDBufferUnits = 512

	// deviceDescBufferUnits is in uint16 units (the API wants the size in bytes, see DeviceDescription).
	deviceDescBufferUnits = 512

	// regTypeSZ is REG_SZ, the registry type SPDRP_DEVICEDESC is documented to have.
	regTypeSZ uint32 = 1
)

// DeviceInfo identifies one present device.
type DeviceInfo struct {
	InstanceID string
	Name       string
}

// SetupDiNextDeviceInfo wraps SetupDiEnumDeviceInfo for iteration: found is false with a nil error when index is
// past the end of the set (ERROR_NO_MORE_ITEMS); any other failure is returned as a wrapped error.
// It sets data.CbSize itself, as the API requires on every call.
func SetupDiNextDeviceInfo(set windows.Handle, index uint32, data *SP_DEVINFO_DATA) (found bool, err error) {
	if data == nil {
		return false, errors.New("SetupDiNextDeviceInfo: nil data")
	}
	data.CbSize = uint32(unsafe.Sizeof(*data))
	res := SetupDiEnumDeviceInfo(set, index, data)
	if res.Succeeded() {
		return true, nil
	}
	if res.ErrIs(windows.ERROR_NO_MORE_ITEMS) {
		return false, nil
	}
	return false, fmt.Errorf("SetupDiEnumDeviceInfo(index=%d) failed: %w", index, res.Err)
}

// DeviceInstanceID returns the device instance ID (eg. `USB\VID_1532&PID_0109\...`) of data within set.
func DeviceInstanceID(set windows.Handle, data *SP_DEVINFO_DATA) (string, error) {
	buf := make([]uint16, deviceInstanceIDBufferUnits)
	var required uint32
	if res := SetupDiGetDeviceInstanceId(set, data, &buf[0], deviceInstanceIDBufferUnits, &required); res.Failed() {
		return "", fmt.Errorf("SetupDiGetDeviceInstanceId failed (required=%d units): %w", required, res.Err)
	}
	return windows.UTF16ToString(buf), nil
}

// DeviceDescription returns the SPDRP_DEVICEDESC registry property of data within set. A device may legitimately
// lack one (the API then fails with ERROR_INVALID_DATA), so callers should treat an error here as non-fatal.
func DeviceDescription(set windows.Handle, data *SP_DEVINFO_DATA) (string, error) {
	// A []uint16 (not []byte) so the later UTF-16 decode never reads a misaligned buffer.
	buf := make([]uint16, deviceDescBufferUnits)
	var regType, requiredBytes uint32
	res := SetupDiGetDeviceRegistryProperty(set, data, SPDRP_DEVICEDESC, &regType,
		(*byte)(unsafe.Pointer(&buf[0])), deviceDescBufferUnits*2, &requiredBytes)
	if res.Failed() {
		return "", fmt.Errorf("SetupDiGetDeviceRegistryProperty(SPDRP_DEVICEDESC) failed (required=%d bytes): %w", requiredBytes, res.Err)
	}
	if regType != regTypeSZ {
		return "", fmt.Errorf("SetupDiGetDeviceRegistryProperty(SPDRP_DEVICEDESC) returned registry type %d instead of REG_SZ(%d)", regType, regTypeSZ)
	}
	// requiredBytes is a byte count; never trust it beyond what our own buffer holds.
	units := min(int(requiredBytes)/2, len(buf))
	return windows.UTF16ToString(buf[:units]), nil
}

// destroyDeviceInfoList releases a device info set; a failure is only logged, as cleanup is best-effort.
func destroyDeviceInfoList(set windows.Handle, who string) {
	if res := SetupDiDestroyDeviceInfoList(set); res.Failed() {
		getLogger().Debug(who+": SetupDiDestroyDeviceInfoList failed", SafeErr(res.Err))
	}
}

// forEachPresentDevice calls fn for every present device (all classes) whose instance ID could be read, until fn
// returns stop=true, fn returns an error (returned as-is) or the set is exhausted. Devices whose instance ID can't be
// read are skipped (counted and logged once at the end) so one broken device can't hide the one that's wanted.
func forEachPresentDevice(who string, fn func(set windows.Handle, data *SP_DEVINFO_DATA, instanceID string) (stop bool, err error)) error {
	set, res := SetupDiGetClassDevs(nil, nil, 0, DIGCF_ALLCLASSES|DIGCF_PRESENT)
	if res.Failed() {
		return fmt.Errorf("%s: SetupDiGetClassDevs failed: %w", who, res.Err)
	}
	defer destroyDeviceInfoList(set, who)

	skipped := 0
	var firstSkipErr error
	defer func() {
		if skipped > 0 {
			getLogger().Debug(who+": skipped devices whose instance ID couldn't be read",
				SafeErr2("first_err", firstSkipErr), slog.Int("skipped", skipped))
		}
	}()

	for i := range uint32(maxDeviceEnumEntries) {
		var data SP_DEVINFO_DATA
		found, nextErr := SetupDiNextDeviceInfo(set, i, &data)
		if nextErr != nil {
			return fmt.Errorf("%s: %w", who, nextErr)
		}
		if !found {
			return nil
		}
		id, idErr := DeviceInstanceID(set, &data)
		if idErr != nil {
			skipped++
			if firstSkipErr == nil {
				firstSkipErr = idErr
			}
			continue
		}
		stop, cbErr := fn(set, &data, id)
		if cbErr != nil {
			return cbErr
		}
		if stop {
			return nil
		}
	}
	return fmt.Errorf("%s: enumeration exceeded the safety limit of %d devices", who, maxDeviceEnumEntries)
}

// FindPresentDevices returns every present device whose instance ID satisfies match (called with the ID as the
// system reports it, so compare case-insensitively). A device lacking a description still gets listed, with a
// placeholder Name.
func FindPresentDevices(match func(instanceID string) bool) ([]DeviceInfo, error) {
	if match == nil {
		return nil, errors.New("FindPresentDevices: nil match func")
	}
	var devices []DeviceInfo
	err := forEachPresentDevice("FindPresentDevices", func(set windows.Handle, data *SP_DEVINFO_DATA, instanceID string) (bool, error) {
		if !match(instanceID) {
			return false, nil
		}
		name, nameErr := DeviceDescription(set, data)
		if nameErr != nil {
			name = fmt.Sprintf("<unknown: %v>", nameErr)
		}
		devices = append(devices, DeviceInfo{InstanceID: instanceID, Name: name})
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return devices, nil
}

// RestartDevice is the pure-Go equivalent of `devcon restart @instanceID`: it finds the present device with exactly
// that instance ID (case-insensitive) and issues DIF_PROPERTYCHANGE/DICS_PROPCHANGE on it. Needs Administrator
// rights; without them the returned error satisfies errors.Is(err, windows.ERROR_ACCESS_DENIED). If no such device
// is present the error satisfies errors.Is(err, ErrDeviceNotFound).
func RestartDevice(instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return errors.New("RestartDevice: empty instance ID")
	}
	restarted := false
	err := forEachPresentDevice("RestartDevice", func(set windows.Handle, data *SP_DEVINFO_DATA, id string) (bool, error) {
		if !strings.EqualFold(id, instanceID) {
			return false, nil
		}
		if restartErr := propertyChangeRestart(set, data); restartErr != nil {
			return true, restartErr
		}
		restarted = true
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("RestartDevice(%q): %w", instanceID, err)
	}
	if !restarted {
		return fmt.Errorf("RestartDevice(%q): %w", instanceID, ErrDeviceNotFound)
	}
	return nil
}

// adminHint returns a short explanatory suffix for the one failure everybody hits first.
func adminHint(err error) string {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return " (administrative privileges required)"
	}
	return ""
}

// propertyChangeRestart does what devcon "restart" does, on an already-located device.
func propertyChangeRestart(set windows.Handle, devInfo *SP_DEVINFO_DATA) error {
	var pcp SP_PROPCHANGE_PARAMS
	pcp.ClassInstallHeader.CbSize = uint32(unsafe.Sizeof(pcp.ClassInstallHeader))
	pcp.ClassInstallHeader.InstallFunction = DIF_PROPERTYCHANGE
	pcp.StateChange = DICS_PROPCHANGE // This is what devcon uses for "restart"
	pcp.Scope = DICS_FLAG_GLOBAL

	if res := SetupDiSetClassInstallParams(set, devInfo, &pcp, uint32(unsafe.Sizeof(pcp))); res.Failed() {
		return fmt.Errorf("SetupDiSetClassInstallParams failed%s: %w", adminHint(res.Err), res.Err)
	}
	if res := SetupDiCallClassInstaller(DIF_PROPERTYCHANGE, set, devInfo); res.Failed() {
		return fmt.Errorf("SetupDiCallClassInstaller (DIF_PROPERTYCHANGE) failed%s: %w", adminHint(res.Err), res.Err)
	}
	return nil
}
