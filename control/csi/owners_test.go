package csi

import (
	"bytes"
	"strings"
	"testing"

	"github.com/flaminio/flaminio/meta/domain"
)

const (
	testOwnerBoot  = "6f1e2d3c-4b5a-4978-8a6b-5c4d3e2f1a0b"
	testOperation  = "1b4e28ba-2fa1-4d2b-883f-0016d3cca427"
	testOperation2 = "9c5b94b1-35ad-49bb-b118-8e8fc24abf80"
)

var testOwnerNS = mountNamespace{Device: 4, Inode: 4026531840}

func u64p(v uint64) *uint64 { return &v }
func strp(s string) *string { return &s }

func testNonce(b byte) stateNonce { return bytes.Repeat([]byte{b}, 32) }

func testStageOwner(path string) ownerRecord {
	return ownerRecord{
		Schema: stateSchema, Path: path, Kind: volumeStagePath, Volume: "vol-1", Stage: path,
		Capability: ownerCapability{AccessType: "mount", AccessMode: 1, FSType: "ext4", Flags: []string{"nodev", "nosuid"}},
		Phase:      phaseReservedUnbound, LeafDev: "0:0", FirstEpoch: 7, BootID: testOwnerBoot, MountNamespace: testOwnerNS,
		MountOptions: []string{}, SuperOptions: []string{}, Operation: testOperation, Purpose: purposeNormal,
	}
}

func testPublishOwner(path, stage string) ownerRecord {
	r := testStageOwner(path)
	r.Kind, r.Stage = volumePublishPath, stage
	return r
}

func testBound(r ownerRecord) ownerRecord {
	r.Phase = phaseBound
	r.DaemonInstance, r.AttachGeneration, r.DeviceDiskseq = u64p(3), u64p(5), u64p(9)
	r.DevicePath, r.DeviceRdev = strp("/dev/ublkb0"), strp("259:1")
	r.AuthorityEpoch, r.TargetNonce = 8, testNonce(0x53)
	return r
}

func testProfile(progress initProgress) incarnationProfile {
	p := incarnationProfile{Schema: stateSchema, Volume: "vol-1", FirstEpoch: 7, Profile: domain.UseProfileExt4, InitializationProgress: progress}
	if progress != progressNone {
		p.Operation, p.AuthorityEpoch, p.TargetNonce, p.Purpose = testOperation, 8, testNonce(0x53), purposeInitialization
	}
	return p
}

const testStagePath = "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.flaminio.io/abc/globalmount"

func TestOwnerRecordCanonicalRoundTrip(t *testing.T) {
	for _, r := range []ownerRecord{testStageOwner(testStagePath), testBound(testStageOwner(testStagePath))} {
		b, err := encodeOwner(r)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeOwner(ownerKey(r.Path), b)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		again, err := encodeOwner(got)
		if err != nil || !bytes.Equal(again, b) {
			t.Fatalf("round trip changed record: %s %v", again, err)
		}
		if _, err := decodeOwner(ownerKey(r.Path+"x"), b); err == nil {
			t.Fatal("record accepted under another key")
		}
	}
	b, _ := encodeOwner(testStageOwner(testStagePath))
	for _, want := range []string{`"daemon_instance":null`, `"target_nonce":""`, `"mount_namespace":{"device":4,"inode":4026531840}`, `"leaf_dev":"0:0"`, `"flags":["nodev","nosuid"]`} {
		if !bytes.Contains(b, []byte(want)) {
			t.Fatalf("canonical owner lacks %s: %s", want, b)
		}
	}
	if !bytes.HasPrefix(b, []byte(`{"schema":1,"path":`)) || !bytes.HasSuffix(b, []byte(`"purpose":"normal"}`)) {
		t.Fatalf("owner field order: %s", b)
	}
}

func TestOwnerRecordStrictDecodeRejects(t *testing.T) {
	r := testBound(testStageOwner(testStagePath))
	b, err := encodeOwner(r)
	if err != nil {
		t.Fatal(err)
	}
	canonical := string(b)
	key := ownerKey(r.Path)
	cases := map[string][2]string{
		"unknown field":      {`{"schema":1,`, `{"extra":1,"schema":1,`},
		"duplicate field":    {`{"schema":1,`, `{"schema":1,"schema":1,`},
		"case variant":       {`"volume":`, `"Volume":`},
		"missing field":      {`"readonly":false,`, ``},
		"null number":        {`"leaf_ino":0`, `"leaf_ino":null`},
		"null object":        {`"mount_namespace":{"device":4,"inode":4026531840}`, `"mount_namespace":null`},
		"null flags":         {`"flags":["nodev","nosuid"]`, `"flags":null`},
		"null tuple":         {`"daemon_instance":3`, `"daemon_instance":null`},
		"null nonce":         {`"target_nonce":"U1NT`, `"target_nonce":null,"x":"U1NT`},
		"bool as number":     {`"readonly":false`, `"readonly":0`},
		"number as string":   {`"first_epoch":7`, `"first_epoch":"7"`},
		"float":              {`"first_epoch":7`, `"first_epoch":7.0`},
		"exponent":           {`"first_epoch":7`, `"first_epoch":7e0`},
		"negative":           {`"leaf_ino":0`, `"leaf_ino":-0`},
		"whitespace":         {`{"schema":1,`, `{ "schema":1,`},
		"noncanonical dev":   {`"device_rdev":"259:1"`, `"device_rdev":"259:01"`},
		"noncanonical nonce": {`"target_nonce":"U1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1M="`, `"target_nonce":"U1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1M"`},
		"short nonce":        {`"target_nonce":"U1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1NTU1M="`, `"target_nonce":"U1NT"`},
		"escaped character":  {`"volume":"vol-1"`, `"volume":"vol` + "\\" + `u002d1"`},
		"invalid utf8":       {`"volume":"vol-1"`, "\"volume\":\"vol-\xff\""},
		"wrong schema":       {`{"schema":1,`, `{"schema":2,`},
		"unknown phase":      {`"phase":"bound"`, `"phase":"mounted"`},
		"string mode":        {`"access_mode":1`, `"access_mode":"1"`},
		"numeric kind":       {`"kind":"stage"`, `"kind":1`},
	}
	for name, c := range cases {
		if !strings.Contains(canonical, c[0]) {
			t.Fatalf("%s: fixture lacks %s", name, c[0])
		}
		bad := strings.Replace(canonical, c[0], c[1], 1)
		if _, err := decodeOwner(key, []byte(bad)); err == nil {
			t.Errorf("%s accepted: %s", name, bad)
		}
	}
	for name, bad := range map[string]string{"trailing newline": canonical + "\n", "trailing object": canonical + "{}", "empty": "", "array": "[" + canonical + "]"} {
		if _, err := decodeOwner(key, []byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	big := r
	big.MountID, big.MountRoot, big.MountFS, big.SourceIno = 41, "/", "ext4", 2
	big.MountOptions = []string{strings.Repeat("o", maxEvidenceBytes)}
	if _, err := encodeOwner(big); err != nil {
		t.Fatalf("bounded evidence refused: %v", err)
	}
	big.MountOptions = []string{strings.Repeat("o", maxEvidenceBytes+1)}
	if _, err := encodeOwner(big); err == nil {
		t.Fatal("oversized evidence string accepted")
	}
	big.MountOptions = nil
	for range 17 {
		big.MountOptions = append(big.MountOptions, strings.Repeat("o", maxEvidenceBytes))
	}
	if _, err := encodeOwner(big); err == nil {
		t.Fatal("record over 64 KiB encoded")
	}
	if _, err := decodeOwner(key, append(b, bytes.Repeat([]byte(" "), maxOwnerRecordBytes)...)); err == nil {
		t.Fatal("oversized bytes decoded")
	}
}

func TestOwnerRecordSemanticRejects(t *testing.T) {
	stage := testStageOwner(testStagePath)
	bound := testBound(stage)
	publish := testBound(testPublishOwner("/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount", testStagePath))
	for _, ok := range []ownerRecord{stage, bound, publish,
		func() ownerRecord { r := stage; r.TargetNonce = testNonce(1); return r }(),
		func() ownerRecord { r := bound; r.Readonly, r.Capability.AccessMode = true, 2; return r }(),
		func() ownerRecord {
			r := bound
			r.Capability = ownerCapability{AccessType: "block", AccessMode: 7, Flags: []string{"noexec", "nosuid", "ro"}}
			r.Readonly = true
			return r
		}(),
		func() ownerRecord { r := bound; r.Created, r.LeafDev, r.LeafIno = true, "8:1", 12; return r }(),
		func() ownerRecord { r := bound; r.Purpose = purposeInitialization; return r }(),
	} {
		if err := ok.validate(); err != nil {
			t.Fatalf("valid owner refused: %v %+v", err, ok)
		}
	}
	bad := map[string]func(*ownerRecord){
		"unbound with tuple":    func(r *ownerRecord) { *r = testBound(stage); r.Phase = phaseReservedUnbound },
		"bound without tuple":   func(r *ownerRecord) { r.Phase = phaseBound; r.AuthorityEpoch, r.TargetNonce = 8, testNonce(1) },
		"partial tuple":         func(r *ownerRecord) { *r = testBound(stage); r.DeviceDiskseq = nil },
		"zero generation":       func(r *ownerRecord) { *r = testBound(stage); r.AttachGeneration = u64p(0) },
		"zero rdev":             func(r *ownerRecord) { *r = testBound(stage); r.DeviceRdev = strp("0:0") },
		"non-ublk device":       func(r *ownerRecord) { *r = testBound(stage); r.DevicePath = strp("/dev/sda") },
		"bound with epoch 0":    func(r *ownerRecord) { *r = testBound(stage); r.AuthorityEpoch = 0 },
		"epoch at FirstEpoch":   func(r *ownerRecord) { r.AuthorityEpoch, r.TargetNonce = 7, testNonce(1) },
		"grant without nonce":   func(r *ownerRecord) { r.AuthorityEpoch = 8 },
		"zero nonce":            func(r *ownerRecord) { r.TargetNonce = make(stateNonce, 32) },
		"short nonce":           func(r *ownerRecord) { r.TargetNonce = testNonce(1)[:31] },
		"created without leaf":  func(r *ownerRecord) { r.Created = true },
		"partial leaf":          func(r *ownerRecord) { r.LeafDev = "8:1" },
		"noncanonical leaf":     func(r *ownerRecord) { r.LeafDev, r.LeafIno = "08:1", 3 },
		"stage links elsewhere": func(r *ownerRecord) { r.Stage = "/other" },
		"publish links itself":  func(r *ownerRecord) { r.Kind = volumePublishPath },
		"relative path":         func(r *ownerRecord) { r.Path, r.Stage = "rel", "rel" },
		"unknown kind":          func(r *ownerRecord) { r.Kind = "mount" },
		"bad volume":            func(r *ownerRecord) { r.Volume = "../v" },
		"zero FirstEpoch":       func(r *ownerRecord) { r.FirstEpoch = 0 },
		"uppercase boot":        func(r *ownerRecord) { r.BootID = strings.ToUpper(testOwnerBoot) },
		"zero namespace":        func(r *ownerRecord) { r.MountNamespace = mountNamespace{} },
		"uppercase operation":   func(r *ownerRecord) { r.Operation = strings.ToUpper(testOperation) },
		"non-v4 operation":      func(r *ownerRecord) { r.Operation = "1b4e28ba-2fa1-1d2b-883f-0016d3cca427" },
		"empty purpose":         func(r *ownerRecord) { r.Purpose = "" },
		"init block stage": func(r *ownerRecord) {
			r.Purpose, r.Capability.AccessType, r.Capability.FSType = purposeInitialization, "block", ""
		},
		"absent mount with root":   func(r *ownerRecord) { r.MountRoot = "/" },
		"absent mount with source": func(r *ownerRecord) { r.SourceIno = 4 },
		"mount without fs":         func(r *ownerRecord) { r.MountID, r.MountRoot = 3, "/" },
		"mount option NUL": func(r *ownerRecord) {
			r.MountID, r.MountRoot, r.MountFS, r.MountOptions = 3, "/", "ext4", []string{"a\x00"}
		},
		"nil options":          func(r *ownerRecord) { r.SuperOptions = nil },
		"reader-only writable": func(r *ownerRecord) { r.Capability.AccessMode = 2 },
		"multi-node mode":      func(r *ownerRecord) { r.Capability.AccessMode = 5 },
		"unsorted flags":       func(r *ownerRecord) { r.Capability.Flags = []string{"nosuid", "nodev"} },
		"duplicate flags":      func(r *ownerRecord) { r.Capability.Flags = []string{"nodev", "nodev", "nosuid"} },
		"unknown flag":         func(r *ownerRecord) { r.Capability.Flags = []string{"nodev", "nosuid", "suid"} },
		"ro and rw":            func(r *ownerRecord) { r.Readonly, r.Capability.Flags = true, []string{"nodev", "nosuid", "ro", "rw"} },
		"ro not readonly":      func(r *ownerRecord) { r.Capability.Flags = []string{"nodev", "nosuid", "ro"} },
		"rw readonly":          func(r *ownerRecord) { r.Readonly, r.Capability.Flags = true, []string{"nodev", "nosuid", "rw"} },
		"two atime":            func(r *ownerRecord) { r.Capability.Flags = []string{"noatime", "nodev", "nosuid", "relatime"} },
		"fs without nosuid":    func(r *ownerRecord) { r.Capability.Flags = []string{"nodev"} },
		"fs type xfs":          func(r *ownerRecord) { r.Capability.FSType = "xfs" },
		"block nodev": func(r *ownerRecord) {
			r.Capability = ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{"nodev"}}
		},
		"block fs type": func(r *ownerRecord) {
			r.Capability = ownerCapability{AccessType: "block", AccessMode: 1, FSType: "ext4", Flags: []string{}}
		},
		"unknown access type":       func(r *ownerRecord) { r.Capability.AccessType = "file" },
		"wrong schema":              func(r *ownerRecord) { r.Schema = 2 },
		"unknown phase":             func(r *ownerRecord) { r.Phase = "mounted" },
		"init publication":          func(r *ownerRecord) { *r = publish; r.Purpose = purposeInitialization },
		"control character in path": func(r *ownerRecord) { r.Path, r.Stage = "/a\nb", "/a\nb" },
	}
	for name, mutate := range bad {
		r := stage
		r.Capability.Flags = append([]string(nil), stage.Capability.Flags...)
		mutate(&r)
		if err := r.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
		if _, err := encodeOwner(r); err == nil && name != "nil options" { // Encoding writes [] for nil.
			t.Errorf("%s encoded", name)
		}
	}
}

func TestProfileRecordStrictSchema(t *testing.T) {
	for _, progress := range []initProgress{progressNone, progressStarted, progressToolSucceeded} {
		p := testProfile(progress)
		b, err := encodeProfile(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeProfile(profileKey("vol-1", 7), b); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if _, err := decodeProfile(profileKey("vol-1", 8), b); err == nil {
			t.Fatal("profile accepted under another incarnation key")
		}
	}
	b, _ := encodeProfile(testProfile(progressNone))
	if string(b) != `{"schema":1,"volume":"vol-1","first_epoch":7,"profile":2,"operation":"","authority_epoch":0,"target_nonce":"","purpose":"","initialization_progress":"none"}` {
		t.Fatalf("profile encoding %s", b)
	}
	if profileKey("vol-1", 7) != stateKey("vol-1:7") || !stateKeyName(profileKey("vol-1", 7)) {
		t.Fatal("profile key is not lowercase SHA-256 of volume:FirstEpoch")
	}
	for name, raw := range map[string]string{
		"string profile": strings.Replace(string(b), `"profile":2`, `"profile":"ext4"`, 1),
		"profile zero":   strings.Replace(string(b), `"profile":2`, `"profile":0`, 1),
		"profile three":  strings.Replace(string(b), `"profile":2`, `"profile":3`, 1),
		"unknown field":  strings.Replace(string(b), `{"schema":1,`, `{"schema":1,"x":0,`, 1),
		"null purpose":   strings.Replace(string(b), `"purpose":""`, `"purpose":null`, 1),
		"oversized":      string(b) + strings.Repeat(" ", maxProfileRecordBytes),
	} {
		if _, err := decodeProfile(profileKey("vol-1", 7), []byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	bad := map[string]func(*incarnationProfile){
		"none with operation":  func(p *incarnationProfile) { p.Operation = testOperation },
		"none with nonce":      func(p *incarnationProfile) { p.TargetNonce = testNonce(1) },
		"none with purpose":    func(p *incarnationProfile) { p.Purpose = purposeNormal },
		"none with epoch":      func(p *incarnationProfile) { p.AuthorityEpoch = 8 },
		"started raw":          func(p *incarnationProfile) { *p = testProfile(progressStarted); p.Profile = domain.UseProfileRaw },
		"started normal":       func(p *incarnationProfile) { *p = testProfile(progressStarted); p.Purpose = purposeNormal },
		"started epoch 0":      func(p *incarnationProfile) { *p = testProfile(progressStarted); p.AuthorityEpoch = 0 },
		"started old epoch":    func(p *incarnationProfile) { *p = testProfile(progressStarted); p.AuthorityEpoch = 7 },
		"started no nonce":     func(p *incarnationProfile) { *p = testProfile(progressStarted); p.TargetNonce = nil },
		"succeeded no op":      func(p *incarnationProfile) { *p = testProfile(progressToolSucceeded); p.Operation = "" },
		"unknown progress":     func(p *incarnationProfile) { p.InitializationProgress = "finished" },
		"unknown profile mode": func(p *incarnationProfile) { p.Profile = domain.UseProfileUnknown },
		"bad volume":           func(p *incarnationProfile) { p.Volume = "" },
		"zero FirstEpoch":      func(p *incarnationProfile) { p.FirstEpoch = 0 },
	}
	for name, mutate := range bad {
		p := testProfile(progressNone)
		mutate(&p)
		if _, err := encodeProfile(p); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestProfileProgressMonotonic(t *testing.T) {
	none, started, done := testProfile(progressNone), testProfile(progressStarted), testProfile(progressToolSucceeded)
	raw := none
	raw.Profile = domain.UseProfileRaw
	rebound := done
	rebound.AuthorityEpoch = 9
	renonce := started
	renonce.TargetNonce = testNonce(0x54)
	type step struct {
		prev  *incarnationProfile
		next  incarnationProfile
		write bool
		ok    bool
	}
	for name, s := range map[string]step{
		"absent to none":            {nil, none, true, true},
		"absent to started":         {nil, started, true, true},
		"absent to succeeded":       {nil, done, false, false},
		"none to none":              {&none, none, false, true},
		"none to started":           {&none, started, true, true},
		"none to succeeded":         {&none, done, false, false},
		"started to started":        {&started, started, false, true},
		"started to succeeded":      {&started, done, true, true},
		"started to none":           {&started, none, false, false},
		"succeeded to started":      {&done, started, false, false},
		"succeeded to none":         {&done, none, false, false},
		"succeeded to itself":       {&done, done, false, true},
		"changed binding":           {&started, rebound, false, false},
		"changed nonce restart":     {&started, renonce, false, false},
		"mode change":               {&none, raw, false, false},
		"raw cannot start":          {&raw, started, false, false},
		"rebinding after succeeded": {&done, rebound, false, false},
	} {
		write, err := checkProfileSuccessor(s.prev, s.next)
		if (err == nil) != s.ok || write != s.write {
			t.Errorf("%s: write=%v err=%v", name, write, err)
		}
	}
}

func TestOwnerSuccessorRules(t *testing.T) {
	unbound := testStageOwner(testStagePath)
	bound := testBound(unbound)
	removing := bound
	removing.Phase = phaseRemoving
	otherNS := mountNamespace{Device: 4, Inode: 99}
	allowed := map[string][2]ownerRecord{
		"bind same operation": {unbound, bound},
		"evidence update": {bound, func() ownerRecord {
			r := bound
			r.Phase, r.MountID, r.MountRoot, r.MountFS = phaseReady, 5, "/", "ext4"
			return r
		}()},
		"to removing":          {bound, removing},
		"unbound reunbound":    {unbound, func() ownerRecord { r := unbound; r.TargetNonce = testNonce(2); return r }()},
		"unbound epoch rises":  {func() ownerRecord { r := unbound; r.AuthorityEpoch, r.TargetNonce = 8, testNonce(1); return r }(), func() ownerRecord { r := unbound; r.AuthorityEpoch, r.TargetNonce = 9, testNonce(2); return r }()},
		"init to new normal":   {func() ownerRecord { r := bound; r.Purpose = purposeInitialization; return r }(), func() ownerRecord { r := unbound; r.Operation = testOperation2; return r }()},
		"namespace to current": {func() ownerRecord { r := bound; r.MountNamespace = otherNS; return r }(), bound},
		"leaf observed":        {unbound, func() ownerRecord { r := unbound; r.Created, r.LeafDev, r.LeafIno = true, "8:1", 4; return r }()},
	}
	for name, c := range allowed {
		if err := c[0].validate(); err != nil {
			t.Fatalf("%s prev invalid: %v", name, err)
		}
		if err := c[1].validate(); err != nil {
			t.Fatalf("%s next invalid: %v", name, err)
		}
		if err := checkOwnerSuccessor(c[0], c[1], testOwnerBoot, testOwnerNS); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	refused := map[string][2]ownerRecord{
		"volume":              {bound, func() ownerRecord { r := bound; r.Volume = "vol-2"; return r }()},
		"capability flags":    {bound, func() ownerRecord { r := bound; r.Capability.Flags = []string{"noatime", "nodev", "nosuid"}; return r }()},
		"access mode":         {bound, func() ownerRecord { r := bound; r.Capability.AccessMode = 7; return r }()},
		"readonly":            {bound, func() ownerRecord { r := bound; r.Readonly, r.Capability.AccessMode = true, 1; return r }()},
		"FirstEpoch":          {unbound, func() ownerRecord { r := unbound; r.FirstEpoch = 6; return r }()},
		"boot":                {bound, func() ownerRecord { r := bound; r.BootID = "7f1e2d3c-4b5a-4978-8a6b-5c4d3e2f1a0b"; return r }()},
		"created cleared":     {func() ownerRecord { r := bound; r.Created, r.LeafDev, r.LeafIno = true, "8:1", 4; return r }(), func() ownerRecord { r := bound; r.LeafDev, r.LeafIno = "8:1", 4; return r }()},
		"leaf changed":        {func() ownerRecord { r := bound; r.LeafDev, r.LeafIno = "8:1", 4; return r }(), func() ownerRecord { r := bound; r.LeafDev, r.LeafIno = "8:1", 5; return r }()},
		"leaf cleared":        {func() ownerRecord { r := bound; r.LeafDev, r.LeafIno = "8:1", 4; return r }(), bound},
		"removing resumes":    {removing, bound},
		"bound to unbound":    {bound, unbound},
		"bound tuple changes": {bound, func() ownerRecord { r := bound; r.AttachGeneration = u64p(6); return r }()},
		"bound epoch changes": {bound, func() ownerRecord { r := bound; r.AuthorityEpoch = 9; return r }()},
		"bound nonce changes": {bound, func() ownerRecord { r := bound; r.TargetNonce = testNonce(2); return r }()},
		"new op stays bound":  {bound, func() ownerRecord { r := bound; r.Operation = testOperation2; return r }()},
		"normal to init": {unbound, func() ownerRecord {
			r := unbound
			r.Operation, r.Purpose = testOperation2, purposeInitialization
			return r
		}()},
		"same op purpose flips": {func() ownerRecord { r := unbound; r.Purpose = purposeInitialization; return r }(), unbound},
		"epoch decreases":       {func() ownerRecord { r := unbound; r.AuthorityEpoch, r.TargetNonce = 9, testNonce(1); return r }(), func() ownerRecord { r := unbound; r.AuthorityEpoch, r.TargetNonce = 8, testNonce(1); return r }()},
		"namespace elsewhere":   {bound, func() ownerRecord { r := bound; r.MountNamespace = otherNS; return r }()},
	}
	for name, c := range refused {
		if err := checkOwnerSuccessor(c[0], c[1], testOwnerBoot, testOwnerNS); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	oldBoot := bound
	oldBoot.BootID, oldBoot.MountNamespace = "7f1e2d3c-4b5a-4978-8a6b-5c4d3e2f1a0b", otherNS
	moved := oldBoot
	moved.MountNamespace = testOwnerNS
	if err := checkOwnerSuccessor(oldBoot, moved, testOwnerBoot, testOwnerNS); err == nil {
		t.Fatal("old-boot owner moved into the current namespace")
	}
}

func TestStateEntryNames(t *testing.T) {
	key := ownerKey("/a")
	for name, want := range map[string]bool{
		key:                  true,
		strings.ToUpper(key): false,
		key[:63]:             false,
		key + ".json":        false,
		".tmp-" + key + "-" + strings.Repeat("a", 32): false,
	} {
		if stateKeyName(name) != want {
			t.Errorf("key %q: %v", name, !want)
		}
	}
	for name, want := range map[string]bool{
		".tmp-" + key + "-0123456789abcdef0123456789abcdef":                     true,
		".tmp-" + key + "-0123456789ABCDEF0123456789abcdef":                     false,
		".tmp-" + key + "-0123456789abcdef0123456789abcde":                      false,
		".tmp-" + key + "-0123456789abcdef0123456789abcdef0":                    false,
		".tmp-" + key[:63] + "-0123456789abcdef0123456789abcdef0":               false,
		".tmp-" + strings.ToUpper(key) + "-0123456789abcdef0123456789abcdef":    false,
		"tmp-" + key + "-0123456789abcdef0123456789abcdef":                      false,
		".tmp-" + key + "_0123456789abcdef0123456789abcdef":                     false,
		".tmp-" + key + "-0123456789abcdef0123456789abcdef/x":                   false,
		".tmp-" + strings.Repeat("g", 64) + "-0123456789abcdef0123456789abcdef": false,
	} {
		if stateTemporaryName(name) != want {
			t.Errorf("temporary %q: %v", name, !want)
		}
	}
}
