package detect

import "testing"

// The table holds the boards Apple sold with one Configuration: 29 of the
// 59 in the device list (research/09-configurations.md).
func TestTheTableHoldsTheBoardsWithOneConfiguration(t *testing.T) {
	if len(oneConfiguration) != 29 {
		t.Fatalf("the table holds %d boards, want 29", len(oneConfiguration))
	}
	for board, want := range map[string][2]int{
		"j274": {8, 8}, "j457": {8, 7}, "j316s": {10, 16}, "j416s": {12, 19}, "j514m": {14, 30}, "j516c": {16, 40},
		"j773g": {10, 10}, "j700": {6, 5}, "j716s": {18, 20}, "j873g": {12, 12},
	} {
		cpu, gpu, ok := OneConfiguration(board)
		if !ok || cpu != want[0] || gpu != want[1] {
			t.Errorf("%s: %d CPU, %d GPU, %v; want %v", board, cpu, gpu, ok, want)
		}
	}
	for _, board := range []string{"j314s", "j313", "j414c", "j416c", "j375d", "j773s", "", "j999"} {
		if _, _, ok := OneConfiguration(board); ok {
			t.Errorf("%s was sold with more than one Configuration, or is unknown, and is in the table", board)
		}
	}
}

func TestBoardIsTheFirstCompatibleOfTheDeviceTree(t *testing.T) {
	for _, c := range []struct {
		compatible []string
		want       string
	}{
		{[]string{"apple,j314s", "apple,t6000", "apple,arm-platform"}, "j314s"},
		{[]string{"apple,j416c", "apple,t6021"}, "j416c"},
		{nil, ""},
		{[]string{"qemu,virt"}, ""},
	} {
		if got := Board(c.compatible); got != c.want {
			t.Errorf("Board(%v) = %q, want %q", c.compatible, got, c.want)
		}
	}
}

func TestCoreCountsAreReadFromAKernelLog(t *testing.T) {
	const m2max = `Sep 27 00:34:30 omarchy-m2-max kernel: Booting Linux on physical CPU 0x0000000000 [0x612f0240]
Sep 27 00:34:30 omarchy-m2-max kernel: smp: Bringing up secondary CPUs ...
Sep 27 00:34:30 omarchy-m2-max kernel: smp: Brought up 1 node, 12 CPUs
Sep 27 00:34:31 omarchy-m2-max kernel: asahi 406400000.gpu:   Number of cores: 40
Sep 27 00:34:31 omarchy-m2-max kernel: asahi 406400000.gpu:   Active cores: 30
`
	if cpu, gpu := CoreCounts(m2max); cpu != 12 || gpu != 30 {
		t.Fatalf("an M2 Max's log: %d CPU, %d GPU", cpu, gpu)
	}
	const monotonic = "[    0.412345] smp: Brought up 1 node, 10 CPUs\n[    3.100000] asahi 406400000.gpu:   Active cores: 16\n"
	if cpu, gpu := CoreCounts(monotonic); cpu != 10 || gpu != 16 {
		t.Fatalf("an M1 Pro's log: %d CPU, %d GPU", cpu, gpu)
	}
	const m3air = `[    0.268877] archlinux kernel: smp: Brought up 1 node, 8 CPUs
[    2.719048] archlinux kernel: aurora 292400000.gpu: Probing...
[    2.719265] archlinux kernel: aurora 292400000.gpu: G15G: T8122 revision 2.0 identity admitted (10 active / 10 slots)
`
	if cpu, gpu := CoreCounts(m3air); cpu != 8 || gpu != 10 {
		t.Fatalf("an M3 Air's log: %d CPU, %d GPU", cpu, gpu)
	}
	const m3pro = `[    0.273900] archlinux kernel: smp: Brought up 1 node, 12 CPUs
[    1.618165] archlinux kernel: aurora-g15 292400000.gpu: T6030 G15S: power acknowledged, version=0x7031100 counts=0x110209 core-mask=0x7fdff
[    1.618168] archlinux kernel: aurora-g15 292400000.gpu: T6030 G15S: cores enabled per cluster: [9, 9]
`
	if cpu, gpu := CoreCounts(m3pro); cpu != 12 || gpu != 18 {
		t.Fatalf("an M3 Pro's log: %d CPU, %d GPU", cpu, gpu)
	}
	const m3max = `[    0.273900] smp: Brought up 1 node, 16 CPUs
[    1.618168] aurora-g15 292400000.gpu: T6031 G15C: cores enabled per cluster: [10, 10, 10, 10]
`
	if cpu, gpu := CoreCounts(m3max); cpu != 16 || gpu != 40 {
		t.Fatalf("an M3 Max's log: %d CPU, %d GPU", cpu, gpu)
	}
	const m4 = `[    0.273900] smp: Brought up 1 node, 10 CPUs
[    1.618168] aurora-g16 292400000.gpu: M4 G16G: 10 cores enabled
`
	if cpu, gpu := CoreCounts(m4); cpu != 10 || gpu != 10 {
		t.Fatalf("an M4's log: %d CPU, %d GPU", cpu, gpu)
	}
	const m4air = `[    0.371799] archlinux kernel: smp: Brought up 1 node, 10 CPUs
[    5.149949] archlinux kernel: aurora-g16 302600000.gpu: T8132: 10 cores enabled
`
	if cpu, gpu := CoreCounts(m4air); cpu != 10 || gpu != 10 {
		t.Fatalf("an M4 Air's log: %d CPU, %d GPU", cpu, gpu)
	}
	const malformedG15 = `[    0.273900] smp: Brought up 1 node, 12 CPUs
[    1.618168] aurora-g15 292400000.gpu: T6030 G15S: cores enabled per cluster: [8 9, 9]
`
	if cpu, gpu := CoreCounts(malformedG15); cpu != 12 || gpu != 0 {
		t.Fatalf("a malformed G15 cluster vector: %d CPU, %d GPU (want 12, 0)", cpu, gpu)
	}
	const zeroClusterG15 = `[    0.273900] smp: Brought up 1 node, 12 CPUs
[    1.618168] aurora-g15 292400000.gpu: T6030 G15S: cores enabled per cluster: [0, 9]
`
	if cpu, gpu := CoreCounts(zeroClusterG15); cpu != 12 || gpu != 0 {
		t.Fatalf("a zero-core G15 cluster vector: %d CPU, %d GPU (want 12, 0)", cpu, gpu)
	}
	const multilineG15 = "[    0.273900] smp: Brought up 1 node, 12 CPUs\n[    1.618168] aurora-g15 292400000.gpu: T6030 G15S: cores enabled per cluster: [9,\n9]\n"
	if cpu, gpu := CoreCounts(multilineG15); cpu != 12 || gpu != 0 {
		t.Fatalf("a multiline G15 cluster vector: %d CPU, %d GPU (want 12, 0)", cpu, gpu)
	}
	const overflowG15 = "[    0.273900] smp: Brought up 1 node, 12 CPUs\n[    1.618168] aurora-g15 292400000.gpu: T6030 G15S: cores enabled per cluster: [9223372036854775807, 1]\n"
	if cpu, gpu := CoreCounts(overflowG15); cpu != 12 || gpu != 0 {
		t.Fatalf("an overflowing G15 cluster vector: %d CPU, %d GPU (want 12, 0)", cpu, gpu)
	}
	const multilineG16 = "[    0.273900] smp: Brought up 1 node, 10 CPUs\n[    1.618168] aurora-g16 292400000.gpu: M4 G16G:\n10 cores enabled\n"
	if cpu, gpu := CoreCounts(multilineG16); cpu != 10 || gpu != 0 {
		t.Fatalf("a multiline G16 line: %d CPU, %d GPU (want 10, 0)", cpu, gpu)
	}
	const overflowG16 = "[    0.273900] smp: Brought up 1 node, 10 CPUs\n[    1.618168] aurora-g16 292400000.gpu: M4 G16G: 9223372036854775808 cores enabled\n"
	if cpu, gpu := CoreCounts(overflowG16); cpu != 10 || gpu != 0 {
		t.Fatalf("an overflowing G16 count: %d CPU, %d GPU (want 10, 0)", cpu, gpu)
	}
	if cpu, gpu := CoreCounts("[    0.4] smp: Brought up 1 node, 8 CPUs\n"); cpu != 8 || gpu != 0 {
		t.Fatalf("a log with no GPU line: %d CPU, %d GPU", cpu, gpu)
	}
	if cpu, gpu := CoreCounts("[    0.000000] Linux version 7.1\n"); cpu != 0 || gpu != 0 {
		t.Fatalf("a log with neither line: %d CPU, %d GPU", cpu, gpu)
	}
	if cpu, _ := CoreCounts("smp: Brought up 1 node, 1 CPU\n"); cpu != 1 {
		t.Fatalf("one CPU: %d", cpu)
	}
}

func TestCoreCountsAuroraCoreMasks(t *testing.T) {
	cases := []struct {
		name    string
		log     string
		wantCPU int
		wantGPU int
	}{
		{
			name: "m4pro14 short-monotonic multiline with trailing zero masks",
			log: `[    0.532832] archlinux kernel: smp: Brought up 1 node, 14 CPUs
[    1.696402] archlinux kernel: aurora 28a600000.gpu: GPU ID registers: 0xa031100 0xa0600 0x11020a 0x40404 0x1320311 0x400c0c02
[    1.696822] archlinux kernel: aurora 28a600000.gpu: Core masks: [
                                     0xfffff,
                                     0x0,
                                     0x0,
                                 ]
[    1.697128] archlinux kernel: aurora 28a600000.gpu: GPU firmware build: Apple GFX 25G83 for T6040 (normalized loaded image)
`,
			wantCPU: 14,
			wantGPU: 20,
		},
		{
			name: "m4pro14 cat multiline with trailing comma",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: GPU ID registers: 0xa031100 0xa0600 0x11020a 0x40404 0x1320311 0x400c0c02
aurora 28a600000.gpu: Core masks: [
    0xfffff,
    0x0,
    0x0,
]
`,
			wantCPU: 14,
			wantGPU: 20,
		},
		{
			name: "single-word 0xfffff on one line",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [0xfffff]
`,
			wantCPU: 14,
			wantGPU: 20,
		},
		{
			name: "single-word 0xfffff multiline without trailing comma",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [
    0xfffff
]
`,
			wantCPU: 14,
			wantGPU: 20,
		},
		{
			name: "multi-word cluster masks with zero and non-zero words",
			log: `[    0.400000] archlinux kernel: smp: Brought up 1 node, 16 CPUs
[    1.500000] archlinux kernel: aurora 28a600000.gpu: Core masks: [
                                     0xfffff,
                                     0xfffff,
                                     0x0,
                                 ]
`,
			wantCPU: 16,
			wantGPU: 40,
		},
		{
			name: "four-cluster mask on one line",
			log: `smp: Brought up 1 node, 16 CPUs
aurora 40a400000.gpu: Core masks: [0x3ff, 0x3ff, 0x3ff, 0x3ff]
`,
			wantCPU: 16,
			wantGPU: 40,
		},
		{
			name: "64-bit max and uppercase hex masks",
			log: `smp: Brought up 1 node, 24 CPUs
aurora 40a400000.gpu: Core masks: [0xFFFFFFFFFFFFFFFF, 0X1F]
`,
			wantCPU: 24,
			wantGPU: 69,
		},
		{
			name: "neo 5-core mask with trailing zero masks",
			log: `[    0.654766] archlinux kernel: aurora 482600000.gpu: Core masks: [
                                     0x1f,
                                     0x0,
                                     0x0,
                                 ]
`,
			wantCPU: 0,
			wantGPU: 5,
		},
		{
			name: "crlf line endings",
			log: "smp: Brought up 1 node, 14 CPUs\r\n" +
				"aurora 28a600000.gpu: Core masks: [\r\n" +
				"    0xfffff,\r\n" +
				"    0x0,\r\n" +
				"    0x0,\r\n" +
				"]\r\n",
			wantCPU: 14,
			wantGPU: 20,
		},
		{
			name: "single zero mask",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [0x0]
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "all zero multiline masks",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [
    0x0,
    0x0,
    0x0,
]
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "empty core masks list",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: []
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "uint64 overflow mask",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [0x10000000000000000, 0xfffff]
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "malformed missing comma",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [
    0xfffff
    0x0
]
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "malformed empty element",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [0xfffff, , 0x0]
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "malformed non-hex mask",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [0xfffff, 0xgg]
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "malformed decimal without 0x prefix",
			log: `smp: Brought up 1 node, 14 CPUs
aurora 28a600000.gpu: Core masks: [1048575, 0]
`,
			wantCPU: 14,
			wantGPU: 0,
		},
		{
			name: "truncated unclosed block before later bracketed log",
			log: `[    0.532832] archlinux kernel: smp: Brought up 1 node, 14 CPUs
[    1.696822] archlinux kernel: aurora 28a600000.gpu: Core masks: [
                                     0xfffff,
[    1.701008] archlinux kernel: [drm] Initialized aurora 1.0.0 for 28a600000.gpu on minor 0
`,
			wantCPU: 14,
			wantGPU: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cpu, gpu := CoreCounts(tc.log)
			if cpu != tc.wantCPU || gpu != tc.wantGPU {
				t.Errorf("CoreCounts() = (%d, %d), want (%d, %d)", cpu, gpu, tc.wantCPU, tc.wantGPU)
			}
		})
	}
}
