// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	defaultBatchSize          = maximumBatchSize
	minimumBatchSize          = 350
	maximumBatchSize          = 4096
	automaticMaximumBatchSize = maximumBatchSize
	gibibyte                  = 1024 * 1024 * 1024
)

type Options struct {
	RawArgs         []string
	BuildArgs       []string
	KeyValues       []string
	KeepGoing       int
	MaxJobs         int
	LoadAverage     float64
	BatchSize       int
	LoadSet         bool
	Static          bool
	Debug           bool
	Dev             bool
	DevAuto         bool
	DevAutoSet      bool
	Plan            bool
	TUILang         string
	TUIDisabled     bool
	TUINoSidebar    bool
	Help            bool
	FullBuild       bool
	Dist            bool
	ShowCommands    bool
	TrustOutput     bool
	AssumeExisting  bool
	ForceReuse      bool
	CleanLogs       bool
	Install         bool
	InstallTarget   string
	InitSigningKeys string
	SignKeys        string
	SignConfig      string
	SignPath        string
	SignCheck       bool
	PackageMode     string
	SkipOTASigning  bool
	Targets         []string
}

const (
	packageModeOTA      = "ota"
	packageModeFastboot = "fastboot"
	packageModeBoth     = "both"
)

func Usage() string {
	locale := ""
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANGUAGE", "LANG"} {
		if locale = strings.TrimSpace(os.Getenv(name)); locale != "" {
			break
		}
	}
	if strings.HasPrefix(strings.ToLower(locale), "zh") {
		return usageChinese
	}
	return usageEnglish
}

const usageEnglish = `Usage: uni [options] [targets...]

Options:
  --tui=MODE          TUI mode: en, zh, off, no-sidebar
  -j N                Max parallel jobs
  -k N                Stop after N failures (-k: unlimited)
  -l N, --max-load=N  Start jobs only below load N
  --batch-size=N      Targets per batch (350-4096)
  --fixed-batch       Keep batch size fixed
  --dry-run           Print schedule without building
  --skip-verify       Skip output check on recovery
  --reuse-outputs     Reuse unlogged outputs (rebuild API checks)
  --reuse-graph       Reuse build graph without source check
  --report            Write build report (default)
  --no-report         Disable build report
  --clean-logs        Delete build logs only
  -i, --install       Install built APK to device
  -s, --device=ID     ADB device serial for --install
  --gen-keys=DIR      Generate signing keys in DIR
  --sign=DIR          Sign build with keys in DIR
  --sign-out=DIR      Output directory for signed packages
  --sign-config=FILE  Extra APK/APEX signing mappings
  --sign-test         Test-sign existing target-files
  --refresh-r8        Rebuild R8 index once
  --auto-r8           Enable automatic R8 index refresh
  --no-auto-r8        Disable automatic R8 index refresh
  showcommands        Print executed commands
  -h, --help          Show this help

Release targets:
  release             Build otapackage and publish OTA package
  release-fastboot    Build updatepackage and publish fastboot package

Examples:
  uni
  uni -j8 otapackage
  uni SystemUI
  uni --no-report -j8 otapackage
`

const usageChinese = `用法: uni [选项] [目标...]

选项:
  --tui=模式          界面模式：en、zh、off、no-sidebar
  -j N                最大并行任务数
  -k N                失败 N 次停止（-k 不限制）
  -l N, --max-load=N  系统负载上限
  --batch-size=N      每批目标数（350-4096）
  --fixed-batch       固定批次大小，不动态调整
  --dry-run           仅预览调度计划，不执行构建
  --skip-verify       恢复构建时跳过产物校验
  --reuse-outputs     复用未记录的已有产物（仍重检 API）
  --reuse-graph       跳过源码检查，直接复用构建图
  --report            写入构建报告（默认开启）
  --no-report         关闭本次构建报告
  --clean-logs        仅清理构建日志
  -i, --install       构建成功后安装 APK
  -s, --device=ID     指定安装设备序列号
  --gen-keys=目录     在指定目录生成签名密钥
  --sign=目录         使用指定目录密钥签名构建
  --sign-out=目录     指定签名包输出目录
  --sign-config=文件  额外 APK/APEX 签名映射
  --sign-test         用已有 target-files 测试签名
  --refresh-r8        本次重建 R8 索引
  --auto-r8           开启 R8 索引自动刷新
  --no-auto-r8        关闭 R8 索引自动刷新
  showcommands        输出实际执行的构建命令
  -h, --help          显示帮助

发布目标:
  release             构建 otapackage 并输出 OTA 包
  release-fastboot    构建 updatepackage 并输出 fastboot 包

示例:
  uni
  uni -j8 otapackage
  uni SystemUI
  uni --no-report -j8 otapackage
`

func parsePositiveInt(value, name string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return n, nil
}

func parseNonNegativeInt(value, name string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", name)
	}
	return n, nil
}

func parsePositiveFloat(value, name string) (float64, error) {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive number", name)
	}
	return n, nil
}

func customValue(args []string, index *int, name string) (string, bool, error) {
	arg := args[*index]
	prefix := name + "="
	if strings.HasPrefix(arg, prefix) {
		return strings.TrimPrefix(arg, prefix), true, nil
	}
	if arg != name {
		return "", false, nil
	}
	if *index+1 >= len(args) {
		return "", true, fmt.Errorf("%s requires a value", name)
	}
	*index = *index + 1
	return args[*index], true, nil
}

func normalizeSingleDashOptions(args []string) []string {
	aliases := map[string]string{
		"-batch-size":    "--batch-size",
		"-tui":           "--tui",
		"-fixed-batch":   "--fixed-batch",
		"-dry-run":       "--dry-run",
		"-skip-verify":   "--skip-verify",
		"-reuse-outputs": "--reuse-outputs",
		"-reuse-graph":   "--reuse-graph",
		"-report":        "--report",
		"-no-report":     "--no-report",
		"-refresh-r8":    "--refresh-r8",
		"-auto-r8":       "--auto-r8",
		"-no-auto-r8":    "--no-auto-r8",
		"-max-load":      "--max-load",
		"-clean-logs":    "--clean-logs",
		"-device":        "--device",
		"-gen-keys":      "--gen-keys",
		"-sign":          "--sign",
		"-sign-out":      "--sign-out",
		"-sign-config":   "--sign-config",
		"-sign-test":     "--sign-test",
	}
	normalized := append([]string(nil), args...)
	for index, arg := range normalized {
		name := arg
		suffix := ""
		if separator := strings.IndexByte(name, '='); separator >= 0 {
			suffix = name[separator:]
			name = name[:separator]
		}
		if replacement, ok := aliases[name]; ok {
			normalized[index] = replacement + suffix
		}
	}
	return normalized
}

func ParseOptions(args []string) (Options, error) {
	options := Options{
		BatchSize: defaultBatchSize,
		KeepGoing: 1,
		RawArgs:   append([]string(nil), args...),
		Debug:     true,
	}
	args = normalizeSingleDashOptions(args)
	legacyOptions := map[string]string{
		"--uni-static":          "--fixed-batch",
		"--uni-plan":            "--dry-run",
		"--uni-trust-output":    "--skip-verify",
		"--uni-assume-existing": "--reuse-outputs",
		"--uni-force-reuse":     "--reuse-graph",
		"--uni-batch-size":      "--batch-size",
		"--static":              "--fixed-batch",
		"--plan":                "--dry-run",
		"--trust-output":        "--skip-verify",
		"--assume-existing":     "--reuse-outputs",
		"--force-reuse":         "--reuse-graph",
		"--debug":               "--report",
		"--no-debug":            "--no-report",
		"--dev":                 "--refresh-r8",
		"--dev-auto":            "--auto-r8",
		"--no-dev-auto":         "--no-auto-r8",
		"--load-average":        "--max-load",
		"--target":              "--device",
		"--init-signing-keys":   "--gen-keys",
		"--sign-keys":           "--sign",
		"--sign-path":           "--sign-out",
		"--sign-check":          "--sign-test",
		"-dev_1":                "--auto-r8",
		"-dev_0":                "--no-auto-r8",
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		legacyName := arg
		if index := strings.IndexByte(legacyName, '='); index >= 0 {
			legacyName = legacyName[:index]
		}
		if replacement, legacy := legacyOptions[legacyName]; legacy {
			return Options{}, fmt.Errorf("%s was renamed to %s", legacyName, replacement)
		}
		switch arg {
		case "-h", "-help", "--help":
			options.Help = true
			continue
		case "--fixed-batch":
			options.Static = true
			continue
		case "--dry-run":
			options.Plan = true
			continue
		case "--skip-verify":
			options.TrustOutput = true
			continue
		case "--reuse-outputs":
			options.AssumeExisting = true
			options.TrustOutput = true
			continue
		case "--reuse-graph":
			options.ForceReuse = true
			continue
		case "--report":
			options.Debug = true
			continue
		case "--no-report":
			options.Debug = false
			continue
		case "--clean-logs":
			options.CleanLogs = true
			continue
		case "-i", "--install":
			options.Install = true
			continue
		case "-s":
			serial, err := parseDeviceSerialArg(args, &i, "-s")
			if err != nil {
				return Options{}, err
			}
			options.InstallTarget = serial
			continue
		case "--sign-test":
			options.SignCheck = true
			continue
		case "--refresh-r8":
			options.Dev = true
			continue
		case "--auto-r8":
			options.DevAuto = true
			options.DevAutoSet = true
			continue
		case "--no-auto-r8":
			options.DevAuto = false
			options.DevAutoSet = true
			continue
		case "showcommands":
			options.ShowCommands = true
			continue
		case "release", "release-fastboot":
			target := "otapackage"
			mode := packageModeOTA
			if arg == "release-fastboot" {
				target = "updatepackage"
				mode = packageModeFastboot
			}
			if options.PackageMode == mode || options.PackageMode == packageModeBoth {
				return Options{}, fmt.Errorf("%s was specified more than once", arg)
			}
			if options.PackageMode == "" {
				options.PackageMode = mode
			} else {
				options.PackageMode = packageModeBoth
			}
			options.BuildArgs = append(options.BuildArgs, target)
			options.Targets = append(options.Targets, target)
			continue
		}
		if serial, matched, err := parseDeviceSerialFlag(args, &i, "--device"); matched {
			if err != nil {
				return Options{}, err
			}
			options.InstallTarget = serial
			continue
		}
		if value, matched, err := customValue(args, &i, "--tui"); matched {
			if err != nil {
				return Options{}, err
			}
			if err := applyTUIOption(&options, value); err != nil {
				return Options{}, err
			}
			continue
		}
		if value, matched, err := customValue(args, &i, "--batch-size"); matched {
			if err != nil {
				return Options{}, err
			}
			batchSize, err := parsePositiveInt(value, "batch size")
			if err != nil {
				return Options{}, err
			}
			if batchSize < minimumBatchSize || batchSize > maximumBatchSize {
				return Options{}, fmt.Errorf("batch size must be between %d and %d", minimumBatchSize, maximumBatchSize)
			}
			options.BatchSize = batchSize
			continue
		}
		if value, matched, err := customValue(args, &i, "--max-load"); matched {
			if err != nil {
				return Options{}, err
			}
			loadAverage, err := parsePositiveFloat(value, "--max-load")
			if err != nil {
				return Options{}, err
			}
			options.LoadAverage = loadAverage
			options.LoadSet = true
			continue
		}
		if value, matched, err := customValue(args, &i, "--sign"); matched {
			if err != nil {
				return Options{}, err
			}
			if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "-") {
				return Options{}, fmt.Errorf("--sign requires a directory")
			}
			options.SignKeys = value
			continue
		}
		if value, matched, err := customValue(args, &i, "--sign-out"); matched {
			if err != nil {
				return Options{}, err
			}
			if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "-") {
				return Options{}, fmt.Errorf("--sign-out requires a directory")
			}
			options.SignPath = value
			continue
		}
		if value, matched, err := customValue(args, &i, "--gen-keys"); matched {
			if err != nil {
				return Options{}, err
			}
			if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "-") {
				return Options{}, fmt.Errorf("--gen-keys requires a directory")
			}
			options.InitSigningKeys = value
			continue
		}
		if value, matched, err := customValue(args, &i, "--sign-config"); matched {
			if err != nil {
				return Options{}, err
			}
			options.SignConfig = value
			continue
		}
		if strings.HasPrefix(arg, "-j") {
			value := strings.TrimPrefix(arg, "-j")
			if value == "" {
				if i+1 < len(args) {
					if _, err := strconv.Atoi(args[i+1]); err == nil {
						i++
						value = args[i]
					}
				}
				if value == "" {
					options.BuildArgs = append(options.BuildArgs, "-j")
					continue
				}
			}
			jobs, err := parsePositiveInt(value, "-j")
			if err != nil {
				return Options{}, err
			}
			options.MaxJobs = jobs
			options.BuildArgs = append(options.BuildArgs, "-j"+strconv.Itoa(jobs))
			continue
		}
		if strings.HasPrefix(arg, "-k") {
			value := strings.TrimPrefix(arg, "-k")
			if value == "" && i+1 < len(args) {
				if _, err := strconv.Atoi(args[i+1]); err == nil {
					i++
					value = args[i]
				}
			}
			if value == "" {
				options.KeepGoing = 0
				options.BuildArgs = append(options.BuildArgs, "-k")
				continue
			}
			keepGoing, err := parseNonNegativeInt(value, "-k")
			if err != nil {
				return Options{}, err
			}
			options.KeepGoing = keepGoing
			options.BuildArgs = append(options.BuildArgs, "-k"+strconv.Itoa(keepGoing))
			continue
		}
		if strings.HasPrefix(arg, "-l") {
			value := strings.TrimPrefix(arg, "-l")
			if value == "" && i+1 < len(args) {
				i++
				value = args[i]
			}
			loadAverage, err := parsePositiveFloat(value, "-l")
			if err != nil {
				return Options{}, err
			}
			options.LoadAverage = loadAverage
			options.LoadSet = true
			continue
		}

		options.BuildArgs = append(options.BuildArgs, arg)
		if strings.ContainsRune(arg, '=') && !strings.HasPrefix(arg, "-") {
			options.KeyValues = append(options.KeyValues, arg)
			continue
		}
		if arg == "dist" {
			options.Dist = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		options.Targets = append(options.Targets, arg)
	}

	if options.CleanLogs && len(options.BuildArgs) > 0 {
		return Options{}, fmt.Errorf("--clean-logs cannot be combined with build arguments")
	}
	if options.CleanLogs {
		options.FullBuild = false
	} else if len(options.Targets) == 0 {
		options.FullBuild = true
	} else {
		for _, target := range options.Targets {
			switch target {
			case "droid", "droidcore", "otapackage", "updatepackage", "bacon":
				options.FullBuild = true
			}
		}
	}
	if err := validateInstallOptions(options); err != nil {
		return Options{}, err
	}
	expectedPackageTargets := 1
	if options.PackageMode == packageModeBoth {
		expectedPackageTargets = 2
	}
	if options.PackageMode != "" && len(options.Targets) != expectedPackageTargets {
		return Options{}, fmt.Errorf("release and release-fastboot cannot be combined with other build targets")
	}
	if options.Dev && options.DevAutoSet && options.DevAuto {
		return Options{}, fmt.Errorf("--refresh-r8 and --auto-r8 cannot be used together")
	}
	if options.InitSigningKeys != "" {
		if len(options.BuildArgs) > 0 || options.SignKeys != "" || options.SignConfig != "" ||
			options.SignPath != "" ||
			options.SignCheck || options.CleanLogs || options.Plan || options.Static ||
			options.Dev || options.DevAutoSet || options.ForceReuse || options.TrustOutput ||
			options.AssumeExisting || options.Dist {
			return Options{}, fmt.Errorf("--gen-keys must be used alone")
		}
		options.FullBuild = false
		return options, nil
	}
	if options.SignConfig != "" && options.SignKeys == "" {
		return Options{}, fmt.Errorf("--sign-config requires --sign")
	}
	if options.SignPath != "" && options.SignKeys == "" {
		return Options{}, fmt.Errorf("--sign-out requires --sign")
	}
	if options.CleanLogs && options.SignKeys != "" {
		return Options{}, fmt.Errorf("--clean-logs cannot be combined with --sign")
	}
	if options.SignCheck && options.SignKeys == "" {
		return Options{}, fmt.Errorf("--sign-test requires --sign")
	}
	if options.SignKeys != "" && (options.TrustOutput || options.AssumeExisting) {
		return Options{}, fmt.Errorf("--sign cannot be combined with --skip-verify or --reuse-outputs")
	}
	if options.SignCheck {
		if len(options.Targets) > 0 || options.Dist {
			return Options{}, fmt.Errorf("--sign-test uses existing target files and cannot be combined with build targets")
		}
		options.FullBuild = false
	} else if options.SignKeys != "" {
		var err error
		options, err = signingBuildOptions(options)
		if err != nil {
			return Options{}, err
		}
	}
	return options, nil
}

func ninjaArgsHaveLoadLimit(value string) bool {
	fields := strings.Fields(value)
	for _, field := range fields {
		if field == "-l" || field == "--load-average" ||
			(strings.HasPrefix(field, "-l") && len(field) > 2) ||
			strings.HasPrefix(field, "--load-average=") {
			return true
		}
	}
	return false
}

func keyValue(keyValues []string, name string) (string, int, bool) {
	prefix := name + "="
	for index, value := range keyValues {
		if strings.HasPrefix(value, prefix) {
			return strings.TrimPrefix(value, prefix), index, true
		}
	}
	return "", -1, false
}

func appendNinjaArgument(keyValues []string, argument string) []string {
	value, index, found := keyValue(keyValues, "NINJA_ARGS")
	if !found {
		value = os.Getenv("NINJA_ARGS")
	}
	value = strings.TrimSpace(value + " " + argument)
	entry := "NINJA_ARGS=" + value
	if found {
		keyValues[index] = entry
		return keyValues
	}
	return append(keyValues, entry)
}

func addNinjaLoadLimit(options Options, keyValues []string) []string {
	if !options.LoadSet {
		return keyValues
	}
	ninjaArgs, _, found := keyValue(keyValues, "NINJA_ARGS")
	if !found {
		ninjaArgs = os.Getenv("NINJA_ARGS")
	}
	extraArgs, _, found := keyValue(keyValues, "NINJA_EXTRA_ARGS")
	if !found {
		extraArgs = os.Getenv("NINJA_EXTRA_ARGS")
	}
	if ninjaArgsHaveLoadLimit(ninjaArgs) || ninjaArgsHaveLoadLimit(extraArgs) {
		return keyValues
	}
	argument := "-l " + strconv.FormatFloat(options.LoadAverage, 'f', -1, 64)
	return appendNinjaArgument(keyValues, argument)
}

func prepareArgs(options Options, jobs int) []string {
	args := make([]string, 0, len(options.BuildArgs)+1)
	for _, arg := range options.BuildArgs {
		if !strings.HasPrefix(arg, "-j") {
			args = append(args, arg)
		}
	}
	return append([]string{"-j" + strconv.Itoa(jobs)}, args...)
}

func phaseArgs(options Options, targets []string, jobs int, dist bool) []string {
	args := []string{"-j" + strconv.Itoa(jobs)}
	if options.KeepGoing == 0 {
		args = append(args, "-k")
	} else if options.KeepGoing != 1 {
		args = append(args, "-k"+strconv.Itoa(options.KeepGoing))
	}
	keyValues := append([]string(nil), options.KeyValues...)
	keyValues = addNinjaLoadLimit(options, keyValues)
	if options.AssumeExisting {
		keyValues = appendNinjaArgument(keyValues, "-d assumeexisting")
	}
	if options.ShowCommands {
		keyValues = appendNinjaArgument(keyValues, "-v")
	}
	args = append(args, keyValues...)
	if dist {
		args = append(args, "dist")
	}
	return append(args, targets...)
}

func parseDeviceSerialArg(args []string, index *int, flagName string) (string, error) {
	value, _, err := customValue(args, index, flagName)
	if err != nil {
		return "", err
	}
	serial := strings.TrimSpace(value)
	if serial == "" || strings.HasPrefix(serial, "-") {
		return "", fmt.Errorf("%s requires a device serial", flagName)
	}
	return serial, nil
}

func parseDeviceSerialFlag(args []string, index *int, flagName string) (string, bool, error) {
	value, matched, err := customValue(args, index, flagName)
	if !matched {
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	serial := strings.TrimSpace(value)
	if serial == "" || strings.HasPrefix(serial, "-") {
		return "", true, fmt.Errorf("%s requires a device serial", flagName)
	}
	return serial, true, nil
}

func validateInstallOptions(options Options) error {
	if !options.Install {
		if options.InstallTarget != "" {
			return fmt.Errorf("--device requires --install")
		}
		return nil
	}
	if len(options.Targets) != 1 {
		return fmt.Errorf("--install requires a single explicit module target")
	}
	if options.Plan || options.FullBuild || options.PackageMode != "" ||
		options.SignCheck || options.SignKeys != "" ||
		options.CleanLogs || options.InitSigningKeys != "" {
		return fmt.Errorf("--install only supports single-phase module builds")
	}
	return nil
}

func applyTUIOption(options *Options, raw string) error {
	tokens := strings.Split(raw, ",")
	applied := false
	for _, token := range tokens {
		part := strings.ToLower(strings.TrimSpace(token))
		if part == "" {
			continue
		}
		applied = true
		switch part {
		case "en", "english":
			options.TUILang = "en"
			options.TUIDisabled = false
		case "zh", "zh-cn", "zh_cn", "cn", "chinese":
			options.TUILang = "zh"
			options.TUIDisabled = false
		case "off", "none", "plain", "false", "0":
			options.TUIDisabled = true
		case "on", "true", "1":
			options.TUIDisabled = false
		case "no-sidebar", "nosidebar", "minimal":
			options.TUINoSidebar = true
		case "sidebar":
			options.TUINoSidebar = false
		default:
			return fmt.Errorf("unsupported --tui value %q (supported: en, zh, off, no-sidebar)", part)
		}
	}
	if !applied {
		return fmt.Errorf("--tui requires a value (supported: en, zh, off, no-sidebar)")
	}
	return nil
}
