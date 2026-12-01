package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

type fakeRunner struct {
	run func(string, ...string) ([]byte, error)
}

func TestListEncodesEmptyCollectionsAsArrays(t *testing.T) {
	manager := &Manager{runner: fakeRunner{run: func(name string, _ ...string) ([]byte, error) {
		if name != "lsblk" {
			return nil, fmt.Errorf("unexpected command %s", name)
		}
		return []byte(`{"blockdevices":[{"name":"sdc","path":"/dev/sdc","type":"disk","size":1000,"mountpoints":[null]}]}`), nil
	}}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(disks)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"partitions":null`) || strings.Contains(string(encoded), `"mountpoints":null`) {
		t.Fatalf("collections must be arrays: %s", encoded)
	}
}

func TestListReportsUsageForMountedPartition(t *testing.T) {
	mountpoint := t.TempDir()
	manager := &Manager{runner: fakeRunner{run: func(name string, _ ...string) ([]byte, error) {
		if name != "lsblk" {
			return nil, fmt.Errorf("unexpected command %s", name)
		}
		return []byte(fmt.Sprintf(`{"blockdevices":[{"name":"sdc","path":"/dev/sdc","type":"disk","size":1000,"mountpoints":[null],"children":[{"name":"sdc1","path":"/dev/sdc1","type":"part","size":900,"mountpoints":[%q]}]}]}`, mountpoint)), nil
	}}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	usage := disks[0].Partitions[0].Usage
	if usage == nil || usage.TotalBytes == 0 || usage.UsedBytes > usage.TotalBytes {
		t.Fatalf("usage = %#v", usage)
	}
}

func TestUsageFromStatfs(t *testing.T) {
	t.Run("prefers Frsize over Bsize", func(t *testing.T) {
		got := usageFromStatfs(unix.Statfs_t{
			Bsize:  65536,
			Frsize: 4096,
			Blocks: 1000,
			Bfree:  200,
			Bavail: 150,
		})
		if got == nil {
			t.Fatal("usage = nil, want non-nil")
		}
		if got.TotalBytes != 1000*4096 || got.UsedBytes != 800*4096 || got.AvailableBytes != 150*4096 {
			t.Fatalf("usage = %#v", got)
		}
	})

	t.Run("falls back to Bsize when Frsize is zero", func(t *testing.T) {
		got := usageFromStatfs(unix.Statfs_t{
			Bsize:  4096,
			Frsize: 0,
			Blocks: 100,
			Bfree:  40,
			Bavail: 35,
		})
		if got == nil {
			t.Fatal("usage = nil, want non-nil")
		}
		if got.TotalBytes != 100*4096 || got.UsedBytes != 60*4096 || got.AvailableBytes != 35*4096 {
			t.Fatalf("usage = %#v", got)
		}
	})

	t.Run("full for non-root user with reserved blocks remaining", func(t *testing.T) {
		got := usageFromStatfs(unix.Statfs_t{
			Frsize: 4096,
			Blocks: 1000,
			Bfree:  50,
			Bavail: 0,
		})
		if got == nil {
			t.Fatal("usage = nil, want non-nil")
		}
		if got.TotalBytes != 1000*4096 || got.UsedBytes != 950*4096 || got.AvailableBytes != 0 {
			t.Fatalf("usage = %#v", got)
		}
	})

	t.Run("clamps invalid counts and rejects non-positive block sizes", func(t *testing.T) {
		if got := usageFromStatfs(unix.Statfs_t{Bsize: 0, Frsize: 0, Blocks: 10}); got != nil {
			t.Fatalf("usage = %#v, want nil", got)
		}
		got := usageFromStatfs(unix.Statfs_t{
			Frsize: 4096,
			Blocks: 100,
			Bfree:  120,
			Bavail: 150,
		})
		if got == nil || got.UsedBytes != 0 || got.AvailableBytes != 100*4096 {
			t.Fatalf("usage = %#v", got)
		}
	})
}

func (r fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	return r.run(name, args...)
}

func TestListReturnsPhysicalDisksAndFallsBackToBlkid(t *testing.T) {
	manager := &Manager{runner: fakeRunner{run: func(name string, args ...string) ([]byte, error) {
		switch name {
		case "lsblk":
			return []byte(`{
              "blockdevices": [
                {"name":"loop0","path":"/dev/loop0","type":"loop","size":1},
                {"name":"sdb","path":"/dev/sdb","type":"disk","size":1000,"model":" Test disk ","serial":" S1 ","pttype":"gpt","mountpoints":[null],"children":[
                  {"name":"sdb1","path":"/dev/sdb1","type":"part","size":900,"fstype":"","uuid":"","mountpoints":["/vol1"]}
                ]}
              ]
            }`), nil
		case "blkid":
			if len(args) != 3 || args[2] != "/dev/sdb1" {
				t.Fatalf("blkid args = %q", args)
			}
			return []byte("TYPE=ext4\nUUID=volume-uuid\n"), nil
		default:
			return nil, fmt.Errorf("unexpected command %s", name)
		}
	}}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(disks) != 1 {
		t.Fatalf("disks = %d, want 1", len(disks))
	}
	disk := disks[0]
	if disk.Model != "Test disk" || disk.Serial != "S1" || !disk.Protected {
		t.Fatalf("disk = %#v", disk)
	}
	if len(disk.Partitions) != 1 {
		t.Fatalf("partitions = %d, want 1", len(disk.Partitions))
	}
	partition := disk.Partitions[0]
	if partition.FileSystem != "ext4" || partition.UUID != "volume-uuid" {
		t.Fatalf("partition = %#v", partition)
	}
}

func TestListReportsZonedGeometry(t *testing.T) {
	manager := &Manager{runner: fakeRunner{run: func(name string, _ ...string) ([]byte, error) {
		if name != "lsblk" {
			return nil, fmt.Errorf("unexpected command %s", name)
		}
		return []byte(`{"blockdevices":[{"name":"zns0","path":"/dev/nvme0n1","type":"disk","size":100000,"zoned":"host-managed","zone-sz":268435456,"zone-wgran":4096,"fstype":"f2fs","uuid":"whole-disk-uuid","mountpoints":[null]}]}`), nil
	}}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if disks[0].Zoned != "host-managed" || disks[0].ZoneSizeBytes != 268435456 || disks[0].ZoneWriteGranularityBytes != 4096 {
		t.Fatalf("disk zoned metadata = %#v", disks[0])
	}
	if len(disks[0].Partitions) != 1 {
		t.Fatalf("partitions = %#v", disks[0].Partitions)
	}
	partition := disks[0].Partitions[0]
	if partition.Path != "/dev/nvme0n1" || partition.Number != 0 || partition.FileSystem != "f2fs" || partition.UUID != "whole-disk-uuid" || partition.Zoned != "host-managed" || partition.ZoneSizeBytes != 268435456 || partition.ZoneWriteGranularityBytes != 4096 {
		t.Fatalf("partition zoned metadata = %#v", partition)
	}
}

func TestListMarksInactiveRAIDAndLVMStackReclaimable(t *testing.T) {
	manager := &Manager{runner: fakeRunner{run: func(name string, _ ...string) ([]byte, error) {
		if name != "lsblk" {
			return nil, fmt.Errorf("unexpected command %s", name)
		}
		return []byte(`{"blockdevices":[{"name":"nvme1n1","path":"/dev/nvme1n1","type":"disk","size":1000,"mountpoints":[null],"children":[{"name":"nvme1n1p1","path":"/dev/nvme1n1p1","type":"part","size":900,"mountpoints":[null],"children":[{"name":"md127","path":"/dev/md127","type":"raid1","size":900,"mountpoints":[null],"children":[{"name":"legacy","path":"/dev/mapper/legacy","type":"lvm","size":900,"mountpoints":[null]}]}]}]}]}`), nil
	}}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(disks) != 1 || !disks[0].Reclaimable || disks[0].Protected || disks[0].System {
		t.Fatalf("disk = %#v", disks)
	}
}

func TestListProtectsMountedStorageStack(t *testing.T) {
	manager := &Manager{runner: fakeRunner{run: func(name string, _ ...string) ([]byte, error) {
		if name != "lsblk" {
			return nil, fmt.Errorf("unexpected command %s", name)
		}
		return []byte(`{"blockdevices":[{"name":"sdb","path":"/dev/sdb","type":"disk","size":1000,"mountpoints":[null],"children":[{"name":"sdb1","path":"/dev/sdb1","type":"part","size":900,"mountpoints":[null],"children":[{"name":"md0","path":"/dev/md0","type":"raid1","size":900,"mountpoints":[null],"children":[{"name":"system","path":"/dev/mapper/system","type":"lvm","size":900,"mountpoints":["/"]}]}]}]}]}`), nil
	}}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(disks) != 1 || !disks[0].Reclaimable || !disks[0].Protected || !disks[0].System {
		t.Fatalf("disk = %#v", disks)
	}
}

type smartMetadataRunner struct {
	lsblkOutput []byte
	smartOutput []byte
	smartErr    error
}

func (r smartMetadataRunner) Run(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name != "lsblk" {
		return nil, fmt.Errorf("unexpected command %s", name)
	}
	return r.lsblkOutput, nil
}

func (r smartMetadataRunner) RunOutput(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name != "smartctl" {
		return nil, fmt.Errorf("unexpected command %s", name)
	}
	return r.smartOutput, r.smartErr
}

func TestListReadsSMARTMetadataEvenWhenSmartctlReportsFailure(t *testing.T) {
	temperature := 62.0
	manager := &Manager{runner: smartMetadataRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"sdb","path":"/dev/sdb","type":"disk","size":1000,"mountpoints":[null]}]}`),
		smartOutput: []byte(fmt.Sprintf(`{"temperature":{"current":%[1]f},"smart_status":{"passed":false}}`, temperature)),
		smartErr:    fmt.Errorf("smartctl exited with status 8"),
	}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if disks[0].TemperatureCelsius == nil || *disks[0].TemperatureCelsius != temperature {
		t.Fatalf("temperature = %#v, want %v", disks[0].TemperatureCelsius, temperature)
	}
	if disks[0].SmartHealth == nil || *disks[0].SmartHealth {
		t.Fatalf("smart health = %#v, want false", disks[0].SmartHealth)
	}
}

func TestListFallsBackToATAAttributeTemperature(t *testing.T) {
	manager := &Manager{runner: smartMetadataRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"sdb","path":"/dev/sdb","type":"disk","size":1000,"mountpoints":[null]}]}`),
		smartOutput: []byte(`{"ata_smart_attributes":{"table":[{"id":194,"raw":{"value":37}}]}}`),
	}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if disks[0].TemperatureCelsius == nil || *disks[0].TemperatureCelsius != 37 {
		t.Fatalf("temperature = %#v, want 37", disks[0].TemperatureCelsius)
	}
}

func TestSmartReturnsCompleteJSONWhenSmartctlReportsFailure(t *testing.T) {
	manager := &Manager{runner: smartMetadataRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"sdb","path":"/dev/sdb","type":"disk","size":1000}]}`),
		smartOutput: []byte(`{"smart_status":{"passed":false},"device":{"name":"/dev/sdb"},"ata_smart_attributes":{"table":[{"id":5,"name":"Reallocated_Sector_Ct","raw":{"value":3}}]}}`),
		smartErr:    fmt.Errorf("smartctl exited with status 8"),
	}}

	data, err := manager.Smart(context.Background(), "/dev/sdb")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(manager.runner.(smartMetadataRunner).smartOutput) {
		t.Fatalf("SMART data = %s, want complete smartctl JSON", data)
	}
}

func TestSmartRejectsNonPhysicalDisk(t *testing.T) {
	manager := &Manager{runner: smartMetadataRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"sdb1","path":"/dev/sdb1","type":"part","size":1000}]}`),
	}}

	if _, err := manager.Smart(context.Background(), "/dev/sdb1"); err == nil {
		t.Fatal("expected non-physical disk to be rejected")
	}
}

type countingSmartRunner struct {
	lsblkOutput []byte
	smartCalls  int
}

func (r *countingSmartRunner) Run(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name != "lsblk" {
		return nil, fmt.Errorf("unexpected command %s", name)
	}
	return r.lsblkOutput, nil
}

func (r *countingSmartRunner) RunOutput(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name == "smartctl" {
		r.smartCalls++
		return []byte(`{"temperature":{"current":35},"smart_status":{"passed":true}}`), nil
	}
	return nil, fmt.Errorf("unexpected command %s", name)
}

func TestListTopologySkipsSmartctl(t *testing.T) {
	runner := &countingSmartRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"sdb","path":"/dev/sdb","type":"disk","size":1000,"mountpoints":[null]}]}`),
	}
	manager := &Manager{runner: runner}

	disks, err := manager.ListTopology(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(disks) != 1 {
		t.Fatalf("disks = %d, want 1", len(disks))
	}
	if runner.smartCalls != 0 {
		t.Fatalf("smartctl called %d times during ListTopology, want 0", runner.smartCalls)
	}
}

func TestListExtractsNVMeDataWrittenAndSolidState(t *testing.T) {
	manager := &Manager{runner: smartMetadataRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"nvme0n1","path":"/dev/nvme0n1","type":"disk","size":1000,"rota":false,"mountpoints":[null]}]}`),
		smartOutput: []byte(`{"device":{"protocol":"NVMe"},"smart_status":{"passed":true},"nvme_smart_health_information_log":{"temperature":42,"power_on_hours":1200,"data_units_written":25000000}}`),
	}}

	disks, err := manager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	disk := disks[0]
	if disk.SolidState == nil || !*disk.SolidState {
		t.Fatalf("SolidState = %#v, want true", disk.SolidState)
	}
	wantWritten := uint64(25000000) * 512000
	if disk.DataWrittenBytes == nil || *disk.DataWrittenBytes != wantWritten {
		t.Fatalf("DataWrittenBytes = %#v, want %d", disk.DataWrittenBytes, wantWritten)
	}
	if disk.PowerOnHours == nil || *disk.PowerOnHours != 1200 {
		t.Fatalf("PowerOnHours = %#v, want 1200", disk.PowerOnHours)
	}
}

func TestListExtractsSATASSDWrittenAndHDDPowerOnHours(t *testing.T) {
	sataSSD := &Manager{runner: smartMetadataRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"sdb","path":"/dev/sdb","type":"disk","size":1000,"mountpoints":[null]}]}`),
		smartOutput: []byte(`{"rotation_rate":0,"logical_block_size":512,"ata_smart_attributes":{"table":[{"id":241,"name":"Host_Writes_32MiB","raw":{"value":1000}}]}}`),
	}}
	disks, err := sataSSD.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := uint64(1000) * 32 * 1024 * 1024
	if disks[0].SolidState == nil || !*disks[0].SolidState {
		t.Fatalf("SATA SSD SolidState = %#v, want true", disks[0].SolidState)
	}
	if disks[0].DataWrittenBytes == nil || *disks[0].DataWrittenBytes != wantBytes {
		t.Fatalf("SATA SSD DataWrittenBytes = %#v, want %d", disks[0].DataWrittenBytes, wantBytes)
	}

	hdd := &Manager{runner: smartMetadataRunner{
		lsblkOutput: []byte(`{"blockdevices":[{"name":"sdc","path":"/dev/sdc","type":"disk","size":4000,"rota":true,"mountpoints":[null]}]}`),
		smartOutput: []byte(`{"rotation_rate":7200,"power_on_time":{"hours":21024},"smart_status":{"passed":true}}`),
	}}
	hddDisks, err := hdd.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if hddDisks[0].SolidState == nil || *hddDisks[0].SolidState {
		t.Fatalf("HDD SolidState = %#v, want false", hddDisks[0].SolidState)
	}
	if hddDisks[0].PowerOnHours == nil || *hddDisks[0].PowerOnHours != 21024 {
		t.Fatalf("HDD PowerOnHours = %#v, want 21024", hddDisks[0].PowerOnHours)
	}
}
