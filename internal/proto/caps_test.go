package proto

import "testing"

func TestVersionAtLeast(t *testing.T) {
	cases := []struct {
		version string
		major   int
		minor   int
		patch   int
		want    bool
	}{
		{"1.1.0", 1, 1, 0, true},
		{"1.0.0", 1, 0, 0, true},
		{"0.9.9", 1, 0, 0, false},
		{"1.0", 1, 0, 0, true},
		{"1", 1, 0, 0, true},
		{"2.0.0", 1, 9, 9, true},
		{"0.9.10", 0, 9, 10, true},
		{"0.9.9", 0, 9, 10, false},
		{"", 0, 0, 0, false},
		{"abc", 0, 0, 0, false},
		{" 1.0.0 ", 1, 0, 0, true},
	}
	for _, c := range cases {
		if got := versionAtLeast(c.version, c.major, c.minor, c.patch); got != c.want {
			t.Errorf("versionAtLeast(%q, %d, %d, %d) = %v，期望 %v",
				c.version, c.major, c.minor, c.patch, got, c.want)
		}
	}
}

func TestSupportsFallsBackOnlyWithoutCaps(t *testing.T) {
	fallback := func(string) bool { return true }
	called := 0
	counting := func(v string) bool {
		called++
		return fallback(v)
	}
	// 远端上报了能力位图：以位图为准，不再看版本。
	if !Caps(CapsAudio).Supports(CapsAudio, "0.0.1", counting) {
		t.Error("位图含 CapsAudio 时应判定支持")
	}
	if Caps(CapsH264|CapsJPEG).Supports(CapsAudio, "9.9.9", counting) {
		t.Error("位图不含 CapsAudio 时应判定不支持")
	}
	if called != 0 {
		t.Errorf("位图非 0 时不应调用版本回退，实际调用 %d 次", called)
	}
	// 旧端未上报（0）：回退版本判断。
	if !Caps(0).Supports(CapsAudio, "0.9.4", counting) {
		t.Error("旧端应回退版本判断")
	}
	if called != 1 {
		t.Errorf("位图为 0 时应调用一次版本回退，实际 %d 次", called)
	}
}

func TestCapsSetsCoverRequiredBits(t *testing.T) {
	agent := AgentCaps()
	for _, bit := range []Caps{
		CapsJPEG, CapsH264, CapsH265, CapsHardwareCodec,
		CapsMultiDisplay, CapsAudio, CapsPrivacy,
		CapsFile, CapsClipboardText, CapsClipboardFiles, CapsClipboardImage,
		CapsDynamicChannel, CapsMediaStream,
		CapsApproval, CapsTools, CapsDirect,
		CapsInputKeyboard, CapsInputMouse,
	} {
		if !agent.Has(bit) {
			t.Errorf("AgentCaps 缺少能力位 %d", bit)
		}
	}
	viewer := ViewerCaps()
	for _, bit := range []Caps{
		CapsJPEG, CapsMultiDisplay, CapsAudio, CapsPrivacy,
		CapsFile, CapsClipboardText, CapsClipboardFiles, CapsClipboardImage,
		CapsDynamicChannel, CapsMediaStream,
		CapsTools, CapsDirect,
		CapsInputKeyboard, CapsInputMouse,
	} {
		if !viewer.Has(bit) {
			t.Errorf("ViewerCaps 缺少能力位 %d", bit)
		}
	}
	// 编码位由主控端按本机解码器补充，基础能力集不应凭空声明 H.264/H.265。
	for _, bit := range []Caps{CapsH264, CapsH265, CapsHardwareCodec} {
		if viewer.Has(bit) {
			t.Errorf("ViewerCaps 不应包含编码能力位 %d", bit)
		}
	}
}
