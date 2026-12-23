package csi

import (
	"bytes"
	"encoding/json"
	"slices"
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
		if _, err := decodeProfile(profileKey("vol-1", 7, ""), b); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if _, err := decodeProfile(profileKey("vol-1", 8, ""), b); err == nil {
			t.Fatal("profile accepted under another incarnation key")
		}
	}
	b, _ := encodeProfile(testProfile(progressNone))
	if string(b) != `{"schema":1,"volume":"vol-1","first_epoch":7,"profile":2,"operation":"","authority_epoch":0,"target_nonce":"","purpose":"","initialization_progress":"none"}` {
		t.Fatalf("profile encoding %s", b)
	}
	if profileKey("vol-1", 7, "") != stateKey("vol-1:7") || !stateKeyName(profileKey("vol-1", 7, "")) {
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
		if _, err := decodeProfile(profileKey("vol-1", 7, ""), []byte(raw)); err == nil {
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

// --- Independent U5b regression checks (test engineer). ---

// The appendix's "Local path schema1" field list, then the U5b additions, typed
// here independently of the struct tags: the canonical bytes are exactly these
// keys in this order, with the decided value encodings, and nothing else (no
// credential, grant or authority_revision field can exist).
func TestOwnerRecordExactCanonicalBytes(t *testing.T) {
	r := testBound(testPublishOwner("/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount", testStagePath))
	r.Capability = ownerCapability{AccessType: "mount", AccessMode: 2, FSType: "ext4", Flags: []string{"nodev", "noexec", "nosuid", "ro"}}
	r.Readonly, r.Phase, r.Created, r.LeafDev, r.LeafIno = true, phaseReady, true, "8:1", 12
	r.MountID, r.MountRoot, r.MountFS, r.SourceIno = 41, "/", "ext4", 2
	r.MountOptions, r.SuperOptions = []string{"ro", "nosuid"}, []string{"ro"}
	got, err := encodeOwner(r)
	if err != nil {
		t.Fatal(err)
	}
	nonce := strings.Repeat("U1NT", 10) + "U1M="
	want := `{"schema":1,"path":"/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount","kind":"publish","volume":"vol-1",` +
		`"stage":"` + testStagePath + `","capability":{"access_type":"mount","access_mode":2,"fs_type":"ext4","flags":["nodev","noexec","nosuid","ro"]},` +
		`"readonly":true,"phase":"ready","created":true,"leaf_dev":"8:1","leaf_ino":12,"first_epoch":7,"daemon_instance":3,"attach_generation":5,` +
		`"boot_id":"` + testOwnerBoot + `","mount_namespace":{"device":4,"inode":4026531840},"device_path":"/dev/ublkb0","device_rdev":"259:1",` +
		`"device_diskseq":9,"mount_id":41,"mount_root":"/","mount_fs":"ext4","mount_options":["ro","nosuid"],"super_options":["ro"],"source_ino":2,` +
		`"operation":"` + testOperation + `","authority_epoch":8,"target_nonce":"` + nonce + `","purpose":"normal"}`
	if string(got) != want {
		t.Fatalf("owner canonical bytes\n got %s\nwant %s", got, want)
	}
	if _, err := decodeOwner(ownerKey(r.Path), []byte(want)); err != nil {
		t.Fatalf("golden owner refused: %v", err)
	}
	unbound := testStageOwner(testStagePath)
	got, _ = encodeOwner(unbound)
	want = `{"schema":1,"path":"` + testStagePath + `","kind":"stage","volume":"vol-1","stage":"` + testStagePath + `",` +
		`"capability":{"access_type":"mount","access_mode":1,"fs_type":"ext4","flags":["nodev","nosuid"]},"readonly":false,` +
		`"phase":"reserved_unbound","created":false,"leaf_dev":"0:0","leaf_ino":0,"first_epoch":7,"daemon_instance":null,"attach_generation":null,` +
		`"boot_id":"` + testOwnerBoot + `","mount_namespace":{"device":4,"inode":4026531840},"device_path":null,"device_rdev":null,"device_diskseq":null,` +
		`"mount_id":0,"mount_root":"","mount_fs":"","mount_options":[],"super_options":[],"source_ino":0,` +
		`"operation":"` + testOperation + `","authority_epoch":0,"target_nonce":"","purpose":"normal"}`
	if string(got) != want {
		t.Fatalf("unbound canonical bytes\n got %s\nwant %s", got, want)
	}
	// Block capability: empty fs_type and an empty (not null) flags list.
	block := testStageOwner(testStagePath)
	block.Capability = ownerCapability{AccessType: "block", AccessMode: 7}
	got, err = encodeOwner(block)
	if err != nil || !bytes.Contains(got, []byte(`"capability":{"access_type":"block","access_mode":7,"fs_type":"","flags":[]}`)) {
		t.Fatalf("block capability encoding %s %v", got, err)
	}
	p := testProfile(progressStarted)
	got, _ = encodeProfile(p)
	want = `{"schema":1,"volume":"vol-1","first_epoch":7,"profile":2,"operation":"` + testOperation + `","authority_epoch":8,` +
		`"target_nonce":"` + nonce + `","purpose":"initialization","initialization_progress":"started"}`
	if string(got) != want {
		t.Fatalf("profile canonical bytes\n got %s\nwant %s", got, want)
	}
	raw := testProfile(progressNone)
	raw.Profile = domain.UseProfileRaw
	if got, _ = encodeProfile(raw); !bytes.Contains(got, []byte(`"profile":1,`)) {
		t.Fatalf("Raw profile mode is not numeric 1: %s", got)
	}
	// A stored grant or credential field is not part of either schema.
	for _, extra := range []string{`"authority_revision":1,`, `"token":"",`, `"handoff":"",`, `"grant":true,`} {
		if _, err := decodeOwner(ownerKey(r.Path), []byte(strings.Replace(string(mustEncodeOwner(t, r)), `"purpose":`, extra+`"purpose":`, 1))); err == nil {
			t.Errorf("owner accepted %s", extra)
		}
		if _, err := decodeProfile(profileKey("vol-1", 7, ""), []byte(strings.Replace(want, `"purpose":`, extra+`"purpose":`, 1))); err == nil {
			t.Errorf("profile accepted %s", extra)
		}
	}
}

func mustEncodeOwner(t *testing.T, r ownerRecord) []byte {
	t.Helper()
	b, err := encodeOwner(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Evidence the store writes with Go's escaping (HTML characters, U+2028,
// control bytes) reads back; the same text unescaped is not canonical.
func TestOwnerRecordEscapedEvidenceRoundTrip(t *testing.T) {
	r := testBound(testStageOwner(testStagePath))
	r.MountID, r.MountFS, r.SourceIno = 41, "ext4", 2
	r.MountRoot = "/a<b>&c" + string(rune(0x2028)) + "d\te\x01"
	r.MountOptions, r.SuperOptions = []string{"x=<&>"}, []string{}
	b := mustEncodeOwner(t, r)
	got, err := decodeOwner(ownerKey(r.Path), b)
	if err != nil || got.MountRoot != r.MountRoot || got.MountOptions[0] != "x=<&>" {
		t.Fatalf("escaped evidence did not round trip: %+v %v", got, err)
	}
	for _, raw := range []string{
		strings.Replace(string(b), `\u003c`, "<", 1),
		strings.Replace(string(b), `\u2028`, string(rune(0x2028)), 1),
		strings.Replace(string(b), `\t`, `\u0009`, 1),
	} {
		if raw == string(b) {
			t.Fatalf("fixture did not change: %s", b)
		}
		if _, err := decodeOwner(ownerKey(r.Path), []byte(raw)); err == nil {
			t.Errorf("noncanonical escaping accepted: %s", raw)
		}
	}
}

// The five-field device tuple is null together exactly in reserved_unbound: any
// single field present while unbound, or absent while bound, is corrupt; and a
// bound operation cannot change any single field of it.
func TestOwnerDeviceTupleNullTogetherPerField(t *testing.T) {
	fields := map[string]func(dst *ownerRecord, src ownerRecord){
		"daemon_instance":   func(d *ownerRecord, s ownerRecord) { d.DaemonInstance = s.DaemonInstance },
		"attach_generation": func(d *ownerRecord, s ownerRecord) { d.AttachGeneration = s.AttachGeneration },
		"device_path":       func(d *ownerRecord, s ownerRecord) { d.DevicePath = s.DevicePath },
		"device_rdev":       func(d *ownerRecord, s ownerRecord) { d.DeviceRdev = s.DeviceRdev },
		"device_diskseq":    func(d *ownerRecord, s ownerRecord) { d.DeviceDiskseq = s.DeviceDiskseq },
	}
	unbound := testStageOwner(testStagePath)
	bound := testBound(unbound)
	changed := bound
	changed.DaemonInstance, changed.AttachGeneration, changed.DeviceDiskseq = u64p(4), u64p(6), u64p(10)
	changed.DevicePath, changed.DeviceRdev = strp("/dev/ublkb1"), strp("259:2")
	for name, set := range fields {
		r := unbound
		set(&r, bound)
		if err := r.validate(); err == nil {
			t.Errorf("reserved_unbound with only %s accepted", name)
		}
		for _, phase := range []ownerPhase{phaseBound, phasePreparing, phaseReady, phaseRemoving} {
			r = bound
			r.Phase = phase
			set(&r, unbound)
			if err := r.validate(); err == nil {
				t.Errorf("%s without %s accepted", phase, name)
			}
		}
		next := bound
		set(&next, changed)
		if err := next.validate(); err != nil {
			t.Fatalf("%s change fixture invalid: %v", name, err)
		}
		if err := checkOwnerSuccessor(bound, next, testOwnerBoot, testOwnerNS); err == nil {
			t.Errorf("bound operation changed %s", name)
		}
	}
	for name, mutate := range map[string]func(*ownerRecord){
		"zero daemon instance": func(r *ownerRecord) { r.DaemonInstance = u64p(0) },
		"zero diskseq":         func(r *ownerRecord) { r.DeviceDiskseq = u64p(0) },
		"noncanonical rdev":    func(r *ownerRecord) { r.DeviceRdev = strp("259:01") },
		"rdev without colon":   func(r *ownerRecord) { r.DeviceRdev = strp("259") },
		"ublk partition":       func(r *ownerRecord) { r.DevicePath = strp("/dev/ublkb0p1") },
		"ublk id out of range": func(r *ownerRecord) { r.DevicePath = strp("/dev/ublkb1048576") },
		"ublk leading zero":    func(r *ownerRecord) { r.DevicePath = strp("/dev/ublkb01") },
	} {
		r := bound
		mutate(&r)
		if err := r.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Epoch 0 means no grant yet (an empty nonce or a persisted challenge); a grant
// has an epoch above FirstEpoch and a valid 32-byte nonzero nonce; every phase
// after reserved_unbound needs a grant. A credential cannot hide in the nonce.
func TestOwnerAuthorityEpochAndNonceRules(t *testing.T) {
	type c struct {
		phase ownerPhase
		epoch uint64
		nonce stateNonce
		ok    bool
	}
	cases := map[string]c{
		"unbound no challenge":        {phaseReservedUnbound, 0, nil, true},
		"unbound challenge":           {phaseReservedUnbound, 0, testNonce(1), true},
		"unbound zero challenge":      {phaseReservedUnbound, 0, make(stateNonce, 32), false},
		"unbound long challenge":      {phaseReservedUnbound, 0, bytes.Repeat([]byte{1}, 33), false},
		"unbound one-byte challenge":  {phaseReservedUnbound, 0, stateNonce{1}, false},
		"unbound granted":             {phaseReservedUnbound, 8, testNonce(1), true},
		"unbound granted no nonce":    {phaseReservedUnbound, 8, nil, false},
		"unbound epoch below first":   {phaseReservedUnbound, 3, testNonce(1), false},
		"unbound epoch at first":      {phaseReservedUnbound, 7, testNonce(1), false},
		"unbound FLCH-sized nonce":    {phaseReservedUnbound, 8, bytes.Repeat([]byte{1}, 134), false},
		"unbound authority-size blob": {phaseReservedUnbound, 8, bytes.Repeat([]byte{1}, 1024), false},
	}
	for _, phase := range []ownerPhase{phaseBound, phasePreparing, phaseReady, phaseRemoving} {
		cases[string(phase)+" granted"] = c{phase, 8, testNonce(1), true}
		cases[string(phase)+" epoch 0 with challenge"] = c{phase, 0, testNonce(1), false}
		cases[string(phase)+" epoch 0 empty"] = c{phase, 0, nil, false}
		cases[string(phase)+" epoch at first"] = c{phase, 7, testNonce(1), false}
		cases[string(phase)+" no nonce"] = c{phase, 8, nil, false}
	}
	for name, tc := range cases {
		r := testStageOwner(testStagePath)
		if tc.phase != phaseReservedUnbound {
			r = testBound(r)
		}
		r.Phase, r.AuthorityEpoch, r.TargetNonce = tc.phase, tc.epoch, tc.nonce
		if err := r.validate(); (err == nil) != tc.ok {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	for name, mutate := range map[string]func(*incarnationProfile){
		"epoch below first": func(p *incarnationProfile) { p.AuthorityEpoch = 3 },
		"zero nonce":        func(p *incarnationProfile) { p.TargetNonce = make(stateNonce, 32) },
		"FLCH-sized nonce":  func(p *incarnationProfile) { p.TargetNonce = bytes.Repeat([]byte{1}, 134) },
		"empty operation":   func(p *incarnationProfile) { p.Operation = "" },
		"empty purpose":     func(p *incarnationProfile) { p.Purpose = "" },
	} {
		for _, progress := range []initProgress{progressStarted, progressToolSucceeded} {
			p := testProfile(progress)
			mutate(&p)
			if err := p.validate(); err == nil {
				t.Errorf("%s %s accepted", progress, name)
			}
		}
	}
	for _, mode := range []domain.UseProfile{domain.UseProfileRaw, domain.UseProfileExt4} {
		p := testProfile(progressNone)
		p.Profile = mode
		if err := p.validate(); err != nil {
			t.Errorf("profile mode %d without progress refused: %v", mode, err)
		}
	}
}

// Which phase changes one operation may make. Refused: leaving removing, and
// returning to reserved_unbound once bound. The forward chain and abandoning
// an intent are allowed. A new operation must start reserved_unbound, and a
// removing owner cannot take a new operation.
func TestOwnerSuccessorPhaseTransitions(t *testing.T) {
	unbound := testStageOwner(testStagePath)
	at := func(phase ownerPhase) ownerRecord {
		if phase == phaseReservedUnbound {
			return unbound
		}
		r := testBound(unbound)
		r.Phase = phase
		return r
	}
	phases := []ownerPhase{phaseReservedUnbound, phaseBound, phasePreparing, phaseReady, phaseRemoving}
	for _, from := range phases {
		for _, to := range phases {
			err := checkOwnerSuccessor(at(from), at(to), testOwnerBoot, testOwnerNS)
			// Same operation: only forward (unbound < bound < preparing < ready),
			// or to removing from any phase; removing is terminal (79-U5b-R1-2).
			forward := from == to || to == phaseRemoving || from != phaseRemoving && slices.Index(phases, from) < slices.Index(phases, to)
			if !forward && err == nil {
				t.Errorf("%s -> %s accepted", from, to)
			}
			if forward && err != nil {
				t.Errorf("%s -> %s refused: %v", from, to, err)
			}
		}
		fresh := unbound
		fresh.Operation = testOperation2
		err := checkOwnerSuccessor(at(from), fresh, testOwnerBoot, testOwnerNS)
		if from == phaseRemoving && err == nil {
			t.Errorf("removing owner took a new operation")
		}
		if from != phaseRemoving && err != nil {
			t.Errorf("%s -> new unbound operation refused: %v", from, err)
		}
		for _, to := range phases[1:] {
			next := at(to)
			next.Operation = testOperation2
			if checkOwnerSuccessor(at(from), next, testOwnerBoot, testOwnerNS) == nil {
				t.Errorf("%s -> new operation already %s", from, to)
			}
		}
	}
}

// Observed leaf evidence is immutable in each component, and observing it (or
// marking a now-observed leaf created) is allowed.
func TestOwnerSuccessorLeafEvidenceComponents(t *testing.T) {
	bound := testBound(testStageOwner(testStagePath))
	seen := bound
	seen.LeafDev, seen.LeafIno = "8:1", 4
	for name, next := range map[string]ownerRecord{
		"dev only":   func() ownerRecord { r := seen; r.LeafDev = "8:2"; return r }(),
		"major only": func() ownerRecord { r := seen; r.LeafDev = "9:1"; return r }(),
		"inode only": func() ownerRecord { r := seen; r.LeafIno = 5; return r }(),
		// A leaf recorded as observed is never relabelled created (79-U5b-R1-3).
		"seen to created": func() ownerRecord { r := seen; r.Created = true; return r }(),
	} {
		if checkOwnerSuccessor(seen, next, testOwnerBoot, testOwnerNS) == nil {
			t.Errorf("leaf %s change accepted", name)
		}
	}
	created := seen
	created.Created = true
	for name, c := range map[string][2]ownerRecord{"observe": {bound, seen}, "observe created": {bound, created}, "keep": {created, created}} {
		if err := checkOwnerSuccessor(c[0], c[1], testOwnerBoot, testOwnerNS); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
}

// Mount IDs are comparable only within their recorded namespace: new mount
// evidence (any component) is recorded only in the current namespace of the
// current boot; clearing it after a verified unmount stays allowed (79-U5b-R1-1).
func TestOwnerSuccessorMountEvidenceNamespace(t *testing.T) {
	otherNS := mountNamespace{Device: 4, Inode: 99}
	oldBoot := "7f1e2d3c-4b5a-4978-8a6b-5c4d3e2f1a0b"
	mounted := testBound(testStageOwner(testStagePath))
	mounted.Phase, mounted.MountID, mounted.MountRoot, mounted.MountFS, mounted.SourceIno = phaseReady, 5, "/", "ext4", 2
	mounted.MountOptions, mounted.SuperOptions = []string{"rw"}, []string{"rw"}
	changes := map[string]func(*ownerRecord){
		"mount id":      func(r *ownerRecord) { r.MountID = 6 },
		"mount root":    func(r *ownerRecord) { r.MountRoot = "/x" },
		"mount fs":      func(r *ownerRecord) { r.MountFS = "xfs" },
		"mount options": func(r *ownerRecord) { r.MountOptions = []string{"ro"} },
		"super options": func(r *ownerRecord) { r.SuperOptions = []string{"ro"} },
		"source inode":  func(r *ownerRecord) { r.SourceIno = 3 },
	}
	for name, mutate := range changes {
		for where, prev := range map[string]ownerRecord{
			"old namespace": func() ownerRecord { r := mounted; r.MountNamespace = otherNS; return r }(),
			"old boot":      func() ownerRecord { r := mounted; r.BootID = oldBoot; return r }(),
		} {
			next := prev
			next.MountOptions, next.SuperOptions = slices.Clone(prev.MountOptions), slices.Clone(prev.SuperOptions)
			mutate(&next)
			if err := next.validate(); err != nil {
				t.Fatalf("%s in %s: %v", name, where, err)
			}
			if checkOwnerSuccessor(prev, next, testOwnerBoot, testOwnerNS) == nil {
				t.Errorf("%s changed in the %s", name, where)
			}
			cleared := prev
			cleared.MountID, cleared.MountRoot, cleared.MountFS, cleared.SourceIno = 0, "", "", 0
			cleared.MountOptions, cleared.SuperOptions = []string{}, []string{}
			if err := checkOwnerSuccessor(prev, cleared, testOwnerBoot, testOwnerNS); err != nil {
				t.Errorf("clearing mount evidence in the %s refused: %v", where, err)
			}
		}
		next := mounted
		next.MountOptions, next.SuperOptions = slices.Clone(mounted.MountOptions), slices.Clone(mounted.SuperOptions)
		mutate(&next)
		if err := checkOwnerSuccessor(mounted, next, testOwnerBoot, testOwnerNS); err != nil {
			t.Errorf("%s changed in the current namespace refused: %v", name, err)
		}
		moved := next
		prev := mounted
		prev.MountNamespace = otherNS
		if err := checkOwnerSuccessor(prev, moved, testOwnerBoot, testOwnerNS); err != nil {
			t.Errorf("%s recorded on moving to the current namespace refused: %v", name, err)
		}
	}
}

// Every component of the owner identity is immutable across a replacement.
func TestOwnerSuccessorIdentityComponents(t *testing.T) {
	bound := testBound(testStageOwner(testStagePath))
	for name, mutate := range map[string]func(*ownerRecord){
		"path":   func(r *ownerRecord) { r.Path, r.Stage = testStagePath+"x", testStagePath+"x" },
		"kind":   func(r *ownerRecord) { r.Kind, r.Stage = volumePublishPath, testStagePath+"x" },
		"stage":  func(r *ownerRecord) { r.Stage = testStagePath + "x" },
		"schema": func(r *ownerRecord) { r.Schema = 2 },
		"access type": func(r *ownerRecord) {
			r.Capability = ownerCapability{AccessType: "block", AccessMode: 1, Flags: []string{"nosuid"}}
		},
		"fs type":    func(r *ownerRecord) { r.Capability.FSType = "" },
		"flag order": func(r *ownerRecord) { r.Capability.Flags = []string{"nodev", "nosuid", "relatime"} },
	} {
		next := bound
		next.Capability.Flags = append([]string(nil), bound.Capability.Flags...)
		mutate(&next)
		if checkOwnerSuccessor(bound, next, testOwnerBoot, testOwnerNS) == nil {
			t.Errorf("%s change accepted", name)
		}
	}
	// A publication's path can change alone (its stage stays linked): only the
	// path comparison refuses it.
	pub := testBound(testPublishOwner("/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount", testStagePath))
	moved := pub
	moved.Path += "2"
	if err := moved.validate(); err != nil {
		t.Fatal(err)
	}
	if checkOwnerSuccessor(pub, moved, testOwnerBoot, testOwnerNS) == nil {
		t.Error("publication path change accepted")
	}
}

// Progress binding is the whole (operation, epoch, nonce, purpose): any change
// is refused, including a same-progress rewrite that must not pass as a no-op.
func TestProfileProgressBindingComponents(t *testing.T) {
	started := testProfile(progressStarted)
	for name, mutate := range map[string]func(*incarnationProfile){
		"operation": func(p *incarnationProfile) { p.Operation = testOperation2 },
		"epoch":     func(p *incarnationProfile) { p.AuthorityEpoch = 9 },
		"nonce":     func(p *incarnationProfile) { p.TargetNonce = testNonce(0x54) },
	} {
		for _, progress := range []initProgress{progressStarted, progressToolSucceeded} {
			next := testProfile(progress)
			mutate(&next)
			if err := next.validate(); err != nil {
				t.Fatalf("fixture %s: %v", name, err)
			}
			if write, err := checkProfileSuccessor(&started, next); err == nil || write {
				t.Errorf("started -> %s with changed %s: write=%v err=%v", progress, name, write, err)
			}
			done := testProfile(progressToolSucceeded)
			if write, err := checkProfileSuccessor(&done, next); err == nil || write {
				t.Errorf("succeeded -> %s with changed %s: write=%v err=%v", progress, name, write, err)
			}
		}
	}
	other := testProfile(progressNone)
	other.Volume = "vol-2"
	if _, err := checkProfileSuccessor(&started, func() incarnationProfile { p := started; p.Volume = "vol-2"; return p }()); err == nil {
		t.Error("profile volume changed")
	}
	if _, err := checkProfileSuccessor(&started, func() incarnationProfile { p := started; p.FirstEpoch = 6; return p }()); err == nil {
		t.Error("profile FirstEpoch changed")
	}
	none := testProfile(progressNone)
	if write, err := checkProfileSuccessor(&none, other); err == nil || write {
		t.Errorf("none rewritten under another volume: %v %v", write, err)
	}
	// None -> started takes any valid initialization binding (none had none).
	rebound := testProfile(progressStarted)
	rebound.Operation, rebound.AuthorityEpoch, rebound.TargetNonce = testOperation2, 12, testNonce(9)
	if write, err := checkProfileSuccessor(&none, rebound); err != nil || !write {
		t.Errorf("none -> started refused: %v %v", write, err)
	}
}

// Capability boundaries beyond the implementer's table.
func TestOwnerCapabilityModesAndFlags(t *testing.T) {
	fs := func(mode uint32, readonly bool, flags ...string) (ownerCapability, bool) {
		return ownerCapability{AccessType: "mount", AccessMode: mode, FSType: "ext4", Flags: flags}, readonly
	}
	block := func(mode uint32, readonly bool, flags ...string) (ownerCapability, bool) {
		if flags == nil {
			flags = []string{}
		}
		return ownerCapability{AccessType: "block", AccessMode: mode, Flags: flags}, readonly
	}
	type c struct {
		cap      ownerCapability
		readonly bool
	}
	mk := func(cp ownerCapability, ro bool) c { return c{cp, ro} }
	for name, tc := range map[string]c{
		"fs mode 1":                 mk(fs(1, false, "nodev", "nosuid")),
		"fs mode 6":                 mk(fs(6, false, "nodev", "nosuid")),
		"fs mode 7":                 mk(fs(7, false, "nodev", "nosuid")),
		"fs mode 2 ro":              mk(fs(2, true, "nodev", "nosuid", "ro")),
		"fs readonly without ro":    mk(fs(1, true, "nodev", "nosuid")),
		"fs rw":                     mk(fs(1, false, "nodev", "nosuid", "rw")),
		"fs nodiratime and noatime": mk(fs(1, false, "noatime", "nodev", "nodiratime", "nosuid")),
		"fs every non-ro flag":      mk(fs(1, false, "nodev", "nodiratime", "noexec", "nosuid", "rw", "strictatime")),
		"block no flags":            mk(block(1, false)),
		"block ro":                  mk(block(2, true, "ro")),
		"block nosuid noexec":       mk(block(6, false, "noexec", "nosuid")),
	} {
		if err := tc.cap.validate(tc.readonly); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for name, tc := range map[string]c{
		"mode 0":                 mk(fs(0, false, "nodev", "nosuid")),
		"mode 3":                 mk(fs(3, false, "nodev", "nosuid")),
		"mode 4":                 mk(fs(4, false, "nodev", "nosuid")),
		"mode 8":                 mk(fs(8, false, "nodev", "nosuid")),
		"mode 2 rw":              mk(fs(2, true, "nodev", "nosuid", "rw")),
		"block mode 2 writable":  mk(block(2, false)),
		"noatime strictatime":    mk(fs(1, false, "noatime", "nodev", "nosuid", "strictatime")),
		"relatime strictatime":   mk(fs(1, false, "nodev", "nosuid", "relatime", "strictatime")),
		"fs without nodev":       mk(fs(1, false, "nosuid")),
		"fs empty type":          ownerCapabilityCase("mount", 1, "", "nodev", "nosuid"),
		"block nil flags":        {ownerCapability{AccessType: "block", AccessMode: 1}, false},
		"block ro not readonly":  mk(block(1, false, "ro")),
		"block rw readonly":      mk(block(1, true, "rw")),
		"flag with comma":        mk(fs(1, false, "nodev", "nosuid,ro")),
		"uppercase flag":         mk(fs(1, false, "NODEV", "nosuid")),
		"empty flag":             mk(fs(1, false, "", "nodev", "nosuid")),
		"mixed-case access type": ownerCapabilityCase("Mount", 1, "ext4", "nodev", "nosuid"),
	} {
		if err := tc.cap.validate(tc.readonly); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func ownerCapabilityCase(accessType string, mode uint32, fsType string, flags ...string) struct {
	cap      ownerCapability
	readonly bool
} {
	return struct {
		cap      ownerCapability
		readonly bool
	}{ownerCapability{AccessType: accessType, AccessMode: mode, FSType: fsType, Flags: flags}, false}
}

// A path that is not valid UTF-8 would be re-encoded with replacement
// characters and no longer match its own key: it is refused before encoding.
func TestOwnerRecordRefusesNonUTF8Paths(t *testing.T) {
	stage := testStageOwner(testStagePath + "\xff")
	if _, err := encodeOwner(stage); err == nil {
		t.Error("non-UTF-8 stage path encoded")
	}
	pub := testPublishOwner("/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount\xfe", testStagePath)
	if _, err := encodeOwner(pub); err == nil {
		t.Error("non-UTF-8 publication path encoded")
	}
	pub = testPublishOwner("/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount", testStagePath+"\xfe")
	if _, err := encodeOwner(pub); err == nil {
		t.Error("non-UTF-8 linked stage encoded")
	}
}

// --- Readonly block devices (readonly raw block, unit RB2). ---

const (
	testPublishPath = "/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-1/pod"
	testReadonlyKey = "3f2a9c41d07e4b6a8e15c2d9a0b7f364"
)

// readonlyAbsent stands for a record without readonly_device in the shape tables.
const readonlyAbsent readonlyDeviceState = ""

func testReadonlyDevice(state readonlyDeviceState) *readonlyDevice {
	switch state {
	case readonlyAbsent:
		return nil
	case readonlyIntent:
		return &readonlyDevice{State: state, Key: testReadonlyKey}
	}
	return &readonlyDevice{State: state, Key: testReadonlyKey, Rdev: "259:4", Diskseq: 41, Size: 1 << 30, LogicalBlockSize: 4096,
		BootID: testOwnerBoot, DaemonInstance: 3, AttachGeneration: 5, FirstEpoch: 7}
}

// testReadonlyPublish is a readonly block publication (mode 7, as two of them share a
// stage) in a phase and device state; the attachment tuple is testBound's.
func testReadonlyPublish(phase ownerPhase, state readonlyDeviceState) ownerRecord {
	r := testPublishOwner(testPublishPath, testStagePath)
	if phase != phaseReservedUnbound {
		r = testBound(r)
	}
	r.Phase, r.Readonly = phase, true
	r.Capability = ownerCapability{AccessType: "block", AccessMode: 7, Flags: []string{}}
	r.ReadonlyDevice = testReadonlyDevice(state)
	return r
}

var (
	ownerPhases    = []ownerPhase{phaseReservedUnbound, phaseBound, phasePreparing, phaseReady, phaseRemoving}
	readonlyStates = []readonlyDeviceState{readonlyAbsent, readonlyIntent, readonlyCreated, readonlyClearing}
	// readonlyShapes lists each state's phases on a readonly block publication, typed here
	// independently of validate: the key is recorded while preparing, the publication is
	// ready only with its created device, and clearing happens only while removing.
	readonlyShapes = map[readonlyDeviceState][]ownerPhase{
		readonlyAbsent:   {phaseReservedUnbound, phaseBound, phasePreparing, phaseRemoving},
		readonlyIntent:   {phasePreparing, phaseRemoving},
		readonlyCreated:  {phasePreparing, phaseReady, phaseRemoving},
		readonlyClearing: {phaseRemoving},
	}
)

// R7, R15: readonly_device sits after purpose with the contract's fields, only on a
// readonly block publication, in the phases its state allows; an intent is its key alone.
// No other record changes a byte (TestOwnerRecordExactCanonicalBytes pins those).
func TestReadonlyDeviceRecordShapes(t *testing.T) {
	for _, state := range readonlyStates {
		for _, phase := range ownerPhases {
			r := testReadonlyPublish(phase, state)
			b, err := encodeOwner(r)
			if want := slices.Contains(readonlyShapes[state], phase); (err == nil) != want {
				t.Errorf("%q in %s: %v, want valid %v", state, phase, err, want)
			}
			if err != nil {
				continue
			}
			got, err := decodeOwner(ownerKey(r.Path), b)
			if err != nil || (got.ReadonlyDevice == nil) != (r.ReadonlyDevice == nil) || got.ReadonlyDevice != nil && *got.ReadonlyDevice != *r.ReadonlyDevice {
				t.Errorf("%q in %s round trip: %+v %v", state, phase, got.ReadonlyDevice, err)
			}
			if r.ReadonlyDevice == nil && bytes.Contains(b, []byte("readonly_device")) {
				t.Errorf("%s record without a device encodes the field: %s", phase, b)
			}
		}
	}
	ready := testReadonlyPublish(phaseReady, readonlyCreated)
	b := mustEncodeOwner(t, ready)
	created := `"readonly_device":{"state":"created","key":"` + testReadonlyKey + `","rdev":"259:4","diskseq":41,"size":1073741824,` +
		`"logical_block_size":4096,"boot_id":"` + testOwnerBoot + `","daemon_instance":3,"attach_generation":5,"first_epoch":7}`
	if want := `"purpose":"normal",` + created + `}`; !bytes.HasSuffix(b, []byte(want)) {
		t.Fatalf("readonly device encoding\n got %s\nwant suffix %s", b, want)
	}
	intent := mustEncodeOwner(t, testReadonlyPublish(phasePreparing, readonlyIntent))
	if want := `"purpose":"normal","readonly_device":{"state":"intent","key":"` + testReadonlyKey + `"}}`; !bytes.HasSuffix(intent, []byte(want)) {
		t.Fatalf("readonly device intent encoding\n got %s\nwant suffix %s", intent, want)
	}
	for name, c := range map[string][2]string{
		"null device":     {created, `"readonly_device":null`},
		"unknown field":   {`"first_epoch":7}`, `"first_epoch":7,"partscan":false}`},
		"missing field":   {`,"diskseq":41`, ``},
		"duplicate field": {`"diskseq":41`, `"diskseq":41,"diskseq":41`},
		"reordered":       {`"rdev":"259:4","diskseq":41`, `"diskseq":41,"rdev":"259:4"`},
		"case variant":    {`"readonly_device"`, `"Readonly_device"`},
		"inner case":      {`"key"`, `"Key"`},
		"string diskseq":  {`"diskseq":41`, `"diskseq":"41"`},
		"whitespace":      {`{"state"`, `{ "state"`},
	} {
		bad := strings.Replace(string(b), c[0], c[1], 1)
		if bad == string(b) {
			t.Fatalf("%s: fixture lacks %s", name, c[0])
		}
		if _, err := decodeOwner(ownerKey(ready.Path), []byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := decodeOwner(ownerKey(ready.Path), bytes.Replace(intent, []byte(`"}}`), []byte(`","rdev":"","diskseq":0}}`), 1)); err == nil {
		t.Error("intent with explicit empty identity accepted")
	}

	// Presence: only on a block publication with effective readonly, which is ready only
	// with its device.
	for name, mutate := range map[string]func(*ownerRecord){
		"ready readonly block without device": func(r *ownerRecord) { r.ReadonlyDevice = nil },
		"writable block":                      func(r *ownerRecord) { r.Readonly = false },
		"readonly filesystem": func(r *ownerRecord) {
			r.Capability = ownerCapability{AccessType: "mount", AccessMode: 7, FSType: "ext4", Flags: []string{"nodev", "nosuid"}}
		},
		"block stage": func(r *ownerRecord) { r.Kind, r.Stage = volumeStagePath, r.Path },
	} {
		r := testReadonlyPublish(phaseReady, readonlyCreated)
		mutate(&r)
		if err := r.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
		if r.ReadonlyDevice != nil {
			r.ReadonlyDevice = nil
			if err := r.validate(); err != nil {
				t.Errorf("%s without the device refused: %v", name, err)
			}
		}
	}

	// Each bad key or identity value alone.
	for name, mutate := range map[string]func(*readonlyDevice){
		"unknown state":         func(d *readonlyDevice) { d.State = "owned" },
		"empty state":           func(d *readonlyDevice) { d.State = "" },
		"empty key":             func(d *readonlyDevice) { d.Key = "" },
		"short key":             func(d *readonlyDevice) { d.Key = d.Key[1:] },
		"long key":              func(d *readonlyDevice) { d.Key += "0" },
		"uppercase key":         func(d *readonlyDevice) { d.Key = strings.ToUpper(d.Key) },
		"uuid key":              func(d *readonlyDevice) { d.Key = testOperation },
		"non-hex key":           func(d *readonlyDevice) { d.Key = strings.Repeat("g", readonlyDeviceKeyHex) },
		"no number":             func(d *readonlyDevice) { d.Rdev = "0:0" },
		"empty number":          func(d *readonlyDevice) { d.Rdev = "" },
		"noncanonical number":   func(d *readonlyDevice) { d.Rdev = "259:04" },
		"the writable device":   func(d *readonlyDevice) { d.Rdev = "259:1" },
		"zero diskseq":          func(d *readonlyDevice) { d.Diskseq = 0 },
		"zero size":             func(d *readonlyDevice) { d.Size = 0 },
		"size off the block":    func(d *readonlyDevice) { d.Size += 512 },
		"zero block":            func(d *readonlyDevice) { d.LogicalBlockSize = 0 },
		"small block":           func(d *readonlyDevice) { d.LogicalBlockSize = 256 },
		"large block":           func(d *readonlyDevice) { d.LogicalBlockSize = 131072 },
		"block no power of two": func(d *readonlyDevice) { d.LogicalBlockSize, d.Size = 1536, 1536*8 },
		"empty boot":            func(d *readonlyDevice) { d.BootID = "" },
		"another boot":          func(d *readonlyDevice) { d.BootID = "7f1e2d3c-4b5a-4978-8a6b-5c4d3e2f1a0b" },
		"zero instance":         func(d *readonlyDevice) { d.DaemonInstance = 0 },
		"another instance":      func(d *readonlyDevice) { d.DaemonInstance = 4 },
		"zero generation":       func(d *readonlyDevice) { d.AttachGeneration = 0 },
		"another generation":    func(d *readonlyDevice) { d.AttachGeneration = 6 },
		"zero FirstEpoch":       func(d *readonlyDevice) { d.FirstEpoch = 0 },
		"another FirstEpoch":    func(d *readonlyDevice) { d.FirstEpoch = 8 },
		"intent with identity":  func(d *readonlyDevice) { d.State = readonlyIntent },
		"intent with diskseq":   func(d *readonlyDevice) { *d = *testReadonlyDevice(readonlyIntent); d.Diskseq = 41 },
		"intent with boot":      func(d *readonlyDevice) { *d = *testReadonlyDevice(readonlyIntent); d.BootID = testOwnerBoot },
		"intent without key":    func(d *readonlyDevice) { *d = readonlyDevice{State: readonlyIntent} },
	} {
		r := testReadonlyPublish(phasePreparing, readonlyCreated)
		mutate(r.ReadonlyDevice)
		if err := r.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
		if _, err := encodeOwner(r); err == nil {
			t.Errorf("%s encoded", name)
		}
	}
	for _, block := range []uint32{512, 65536} {
		r := testReadonlyPublish(phasePreparing, readonlyCreated)
		r.ReadonlyDevice.LogicalBlockSize = block
		if err := r.validate(); err != nil {
			t.Errorf("block size %d refused: %v", block, err)
		}
	}
}

// R9, R10: every pair of valid shapes. The device moves only forward, absent -> intent
// -> created -> clearing, one step at a time, in the phases listed here; an unchanged
// device follows the phase order alone. The key never changes, and the identity is fixed
// once durable.
func TestReadonlyDeviceSuccessors(t *testing.T) {
	type shape struct {
		state readonlyDeviceState
		phase ownerPhase
	}
	// steps lists the allowed device changes by (from, to) state and the phases they need.
	steps := map[[2]readonlyDeviceState]func(from, to ownerPhase) bool{
		{readonlyAbsent, readonlyIntent}:    func(_, to ownerPhase) bool { return to == phasePreparing },
		{readonlyIntent, readonlyCreated}:   func(from, to ownerPhase) bool { return from == phasePreparing && to == phasePreparing },
		{readonlyCreated, readonlyClearing}: func(_, to ownerPhase) bool { return to == phaseRemoving },
	}
	var shapes []shape
	for _, state := range readonlyStates {
		for _, phase := range readonlyShapes[state] {
			shapes = append(shapes, shape{state, phase})
		}
	}
	identity := map[string]func(*readonlyDevice){
		"rdev":       func(d *readonlyDevice) { d.Rdev = "259:5" },
		"diskseq":    func(d *readonlyDevice) { d.Diskseq++ },
		"size":       func(d *readonlyDevice) { d.Size *= 2 },
		"block size": func(d *readonlyDevice) { d.LogicalBlockSize = 512 },
	}
	for _, from := range shapes {
		for _, to := range shapes {
			prev, next := testReadonlyPublish(from.phase, from.state), testReadonlyPublish(to.phase, to.state)
			phaseOK := from.phase == to.phase || to.phase == phaseRemoving ||
				from.phase != phaseRemoving && slices.Index(ownerPhases, from.phase) < slices.Index(ownerPhases, to.phase)
			deviceOK := from.state == to.state
			if step, ok := steps[[2]readonlyDeviceState{from.state, to.state}]; ok {
				deviceOK = step(from.phase, to.phase)
			}
			want := phaseOK && deviceOK
			if err := checkOwnerSuccessor(prev, next, testOwnerBoot, testOwnerNS); (err == nil) != want {
				t.Errorf("%v -> %v: %v, want allowed %v", from, to, err, want)
			}
			if !want || next.ReadonlyDevice == nil {
				continue
			}
			// The key never changes.
			rekeyed := next
			rekeyed.ReadonlyDevice = testReadonlyDevice(to.state)
			rekeyed.ReadonlyDevice.Key = "0123456789abcdef0123456789abcdef"
			if err := rekeyed.validate(); err != nil {
				t.Fatal(err)
			}
			if prev.ReadonlyDevice != nil && checkOwnerSuccessor(prev, rekeyed, testOwnerBoot, testOwnerNS) == nil {
				t.Errorf("%v -> %v changed the key", from, to)
			}
			// A durable identity never changes.
			if from.state != readonlyCreated && from.state != readonlyClearing {
				continue
			}
			for name, mutate := range identity {
				changed := next
				changed.ReadonlyDevice = testReadonlyDevice(to.state)
				mutate(changed.ReadonlyDevice)
				if err := changed.validate(); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if checkOwnerSuccessor(prev, changed, testOwnerBoot, testOwnerNS) == nil {
					t.Errorf("%v -> %v changed the %s", from, to, name)
				}
			}
		}
		// A new operation starts unbound, without a device: it must not drop a recorded one.
		fresh := testReadonlyPublish(phaseReservedUnbound, readonlyAbsent)
		fresh.Operation = testOperation2
		err := checkOwnerSuccessor(testReadonlyPublish(from.phase, from.state), fresh, testOwnerBoot, testOwnerNS)
		if want := from.state == readonlyAbsent && from.phase != phaseRemoving; (err == nil) != want {
			t.Errorf("%v -> new operation: %v, want allowed %v", from, err, want)
		}
	}
	// An identity recorded before the key was durable is refused (R9), whatever the phase.
	for _, phase := range []ownerPhase{phaseBound, phasePreparing} {
		if err := checkReadonlyDeviceSuccessor(testReadonlyPublish(phase, readonlyAbsent), testReadonlyPublish(phasePreparing, readonlyCreated)); err == nil {
			t.Errorf("identity recorded from %s without its intent", phase)
		}
	}
}

// previousOwnerRecord is the owner record as merged before readonly_device.
type previousOwnerRecord struct {
	Schema           uint32           `json:"schema"`
	Path             string           `json:"path"`
	Kind             volumePathKind   `json:"kind"`
	Volume           string           `json:"volume"`
	Stage            string           `json:"stage"`
	Capability       ownerCapability  `json:"capability"`
	Readonly         bool             `json:"readonly"`
	Phase            ownerPhase       `json:"phase"`
	Created          bool             `json:"created"`
	LeafDev          string           `json:"leaf_dev"`
	LeafIno          uint64           `json:"leaf_ino"`
	FirstEpoch       uint64           `json:"first_epoch"`
	DaemonInstance   *uint64          `json:"daemon_instance"`
	AttachGeneration *uint64          `json:"attach_generation"`
	BootID           string           `json:"boot_id"`
	MountNamespace   mountNamespace   `json:"mount_namespace"`
	DevicePath       *string          `json:"device_path"`
	DeviceRdev       *string          `json:"device_rdev"`
	DeviceDiskseq    *uint64          `json:"device_diskseq"`
	MountID          uint64           `json:"mount_id"`
	MountRoot        string           `json:"mount_root"`
	MountFS          string           `json:"mount_fs"`
	MountOptions     []string         `json:"mount_options"`
	SuperOptions     []string         `json:"super_options"`
	SourceIno        uint64           `json:"source_ino"`
	Operation        string           `json:"operation"`
	AuthorityEpoch   uint64           `json:"authority_epoch"`
	TargetNonce      stateNonce       `json:"target_nonce"`
	Purpose          operationPurpose `json:"purpose"`
}

// decodePrevious is the previous reader's strict decode of one owner record: the store
// runs it on every record at recovery and listing, so one refusal refuses the whole state.
func decodePrevious(b []byte) error {
	var r previousOwnerRecord
	return decodeState(b, maxOwnerRecordBytes, &r, func() ([]byte, error) { return encodeState(r, maxOwnerRecordBytes) })
}

// R15: the schema stays 1; the previous reader reads every record without a readonly
// device byte for byte as this one writes it, and refuses any record that has one.
func TestPreviousReaderRefusesReadonlyDevice(t *testing.T) {
	ready := testBound(testPublishOwner("/var/lib/kubelet/pods/p/volumes/kubernetes.io~csi/pv/mount", testStagePath))
	ready.Phase, ready.MountID, ready.MountRoot, ready.MountFS, ready.SourceIno = phaseReady, 41, "/", "ext4", 2
	ready.MountOptions, ready.SuperOptions = []string{"nosuid"}, []string{"rw"}
	without := []ownerRecord{testStageOwner(testStagePath), testBound(testStageOwner(testStagePath)), ready}
	for _, phase := range readonlyShapes[readonlyAbsent] {
		without = append(without, testReadonlyPublish(phase, readonlyAbsent))
	}
	for _, r := range without {
		b := mustEncodeOwner(t, r)
		if err := decodePrevious(b); err != nil {
			t.Errorf("previous reader refused a %s %s record without a readonly device: %v\n%s", r.Kind, r.Phase, err, b)
		}
		if !bytes.HasPrefix(b, []byte(`{"schema":1,`)) {
			t.Errorf("schema changed: %s", b)
		}
	}
	for _, state := range readonlyStates[1:] {
		for _, phase := range readonlyShapes[state] {
			b := mustEncodeOwner(t, testReadonlyPublish(phase, state))
			if err := decodePrevious(b); err == nil || !strings.Contains(err.Error(), "readonly_device") {
				t.Errorf("previous reader on a %s device in %s: %v", state, phase, err)
			}
		}
	}
}

// Whatever decodes is valid, canonical and under its own key; a readonly device sits only
// on a readonly block publication in a phase its state allows, and such a publication is
// ready only with its created device.
func FuzzOwnerRecordDecode(f *testing.F) {
	seeds := []ownerRecord{testStageOwner(testStagePath), testBound(testPublishOwner(testPublishPath, testStagePath))}
	for _, state := range readonlyStates {
		for _, phase := range readonlyShapes[state] {
			seeds = append(seeds, testReadonlyPublish(phase, state))
		}
	}
	for _, r := range seeds {
		b, err := encodeOwner(r)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
		f.Add(bytes.Replace(b, []byte(`"readonly_device":{`), []byte(`"readonly_device":null,"x":{`), 1))
		f.Add(bytes.Replace(b, []byte(`"state":"created"`), []byte(`"state":"intent"`), 1))
		f.Add(bytes.Replace(b, []byte(`"readonly":true`), []byte(`"readonly":false`), 1))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var loose ownerRecord
		_ = json.Unmarshal(b, &loose) // Only for the key.
		r, err := decodeOwner(ownerKey(loose.Path), b)
		if err != nil {
			return
		}
		again, err := encodeOwner(r)
		if err != nil || !bytes.Equal(again, b) || len(b) > maxOwnerRecordBytes {
			t.Fatalf("decoded record is not canonical: %s %v", again, err)
		}
		if _, err := decodeOwner(ownerKey(r.Path+"x"), b); err == nil {
			t.Fatal("record decoded under another key")
		}
		readonlyBlock := r.Kind == volumePublishPath && r.block() && r.Readonly
		d := r.ReadonlyDevice
		if d != nil && !readonlyBlock || (d != nil) != bytes.Contains(b, []byte(`,"readonly_device":{`)) {
			t.Fatalf("readonly device misplaced: %s", b)
		}
		state := readonlyAbsent
		if d != nil {
			state = d.State
			if !lowerHex(d.Key, readonlyDeviceKeyHex) || (state == readonlyIntent) != (d.Rdev == "") {
				t.Fatalf("readonly device key or identity: %s", b)
			}
		}
		if readonlyBlock && !slices.Contains(readonlyShapes[state], r.Phase) {
			t.Fatalf("readonly device %q in %s", state, r.Phase)
		}
	})
}

func TestSchema2OwnerRequiresLegacyLIDAndRefusesMismatch(t *testing.T) {
	lid := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	ok := testStageOwner(testStagePath)
	ok.Schema, ok.FirstEpoch, ok.IdentityProfile, ok.LegacyIncarnation = 2, 0, "legacy-lid-v1", strp(lid)
	if err := ok.validate(); err != nil {
		t.Fatalf("valid schema2 owner refused: %v", err)
	}
	b, err := encodeOwner(ok)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeOwner(ownerKey(ok.Path), b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Schema != 2 || got.FirstEpoch != 0 || got.IdentityProfile != "legacy-lid-v1" || got.LegacyIncarnation == nil || *got.LegacyIncarnation != lid {
		t.Fatalf("schema2 round trip: %+v", got)
	}

	bad := map[string]func(*ownerRecord){
		"positive first epoch": func(r *ownerRecord) { r.FirstEpoch = 7 },
		"missing profile":      func(r *ownerRecord) { r.IdentityProfile = "" },
		"wrong profile":        func(r *ownerRecord) { r.IdentityProfile = "positive-v1" },
		"missing LID":          func(r *ownerRecord) { r.LegacyIncarnation = nil },
		"zero LID":             func(r *ownerRecord) { r.LegacyIncarnation = strp("00000000-0000-0000-0000-000000000000") },
		"init purpose":         func(r *ownerRecord) { r.Purpose = purposeInitialization },
		"schema1 with LID": func(r *ownerRecord) {
			r.Schema, r.FirstEpoch, r.IdentityProfile, r.LegacyIncarnation = 1, 7, "legacy-lid-v1", strp(lid)
		},
	}
	for name, mutate := range bad {
		r := ok
		mutate(&r)
		if err := r.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
