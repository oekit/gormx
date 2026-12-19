package postgresdrv

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	pkgerrors "github.com/oekit/pkg/errors"
)

// validateDSN 构造期校验 PostgreSQL DSN（#374）：只认 DSN 里显式写了什么，
// 不套 PG* 环境变量与 libpq 默认——「未显式给 host」不是「改连本机」的暗号，
// 而是配置缺口，必须 fail-fast（与 gormx.OpenMySQL 同口径）。
//
// 语法最终仍由 pgx 解析（与 gorm.io/driver/postgres 同源）；这里只提前抓
// 两类配置缺口：host 为空、port 非法。支持 URL（postgres:// / postgresql://）
// 与 keyword/value 两种 DSN 形态，以及逗号分隔的多 host/port（pgx 同款）。
func validateDSN(dsn string) error {
	if strings.TrimSpace(dsn) == "" {
		return pkgerrors.New("postgresdrv: postgres dsn is empty")
	}
	settings, err := parseDSN(dsn)
	if err != nil {
		return pkgerrors.Wrapf(err, "postgresdrv: parse postgres dsn")
	}

	host, ok := settings["host"]
	if !ok || strings.TrimSpace(host) == "" {
		return pkgerrors.New("postgresdrv: postgres dsn host is empty (config key host)")
	}
	hosts := strings.Split(host, ",")
	for _, h := range hosts {
		if h == "" {
			return pkgerrors.New("postgresdrv: postgres dsn host list contains empty entry")
		}
	}

	portRaw, hasPort := settings["port"]
	if !hasPort {
		// 未写 port 时驱动默认 5432，不是配置缺口。
		return nil
	}
	ports := strings.Split(portRaw, ",")
	// 与 pgx/libpq 同款（pgconn/config.go）：恰好 1 个 port 作用于全部
	// host；port 数 >1 且 ≠ host 数 ⇒ 驱动侧本就拒绝（could not match N
	// port numbers to M hosts），构造期同口径拒绝，不猜映射关系。
	if len(ports) > 1 && len(ports) != len(hosts) {
		return pkgerrors.Newf("postgresdrv: postgres dsn could not match %d port numbers to %d hosts", len(ports), len(hosts))
	}
	for i := range hosts {
		p := ports[0]
		if i < len(ports) {
			p = ports[i]
		}
		if p == "" {
			return pkgerrors.New("postgresdrv: postgres dsn port is empty")
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return pkgerrors.Newf("postgresdrv: postgres dsn port %q out of range 1..65535", p)
		}
	}
	return nil
}

// parseDSN 按 pgx 的两种连接串形态提取校验关心的 host/port 原始设置。
// 与 pgx 一样不套环境变量/默认值：调用方漏写 host 会被明确拒绝，而不是
// 悄悄落到本机 socket。
func parseDSN(dsn string) (map[string]string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return parseURLSettings(dsn)
	}
	return parseKeywordSettings(dsn)
}

// parseURLSettings 解析 URL 形态的 DSN（含逗号分隔的多 host/port）。
// 查询参数后写覆盖 URL 中的 host/port（pgx 同款优先级）。
func parseURLSettings(dsn string) (map[string]string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, err
	}
	settings := make(map[string]string)
	var hosts, ports []string
	for _, hp := range strings.Split(u.Host, ",") {
		if hp == "" {
			continue
		}
		if isIPOnly(hp) {
			hosts = append(hosts, strings.Trim(hp, "[]"))
			continue
		}
		h, p, err := net.SplitHostPort(hp)
		if err != nil {
			return nil, err
		}
		if h != "" {
			hosts = append(hosts, h)
		}
		if p != "" {
			ports = append(ports, p)
		}
	}
	if len(hosts) > 0 {
		settings["host"] = strings.Join(hosts, ",")
	}
	if len(ports) > 0 {
		settings["port"] = strings.Join(ports, ",")
	}
	for k, v := range u.Query() {
		if k != "host" && k != "port" {
			continue
		}
		if len(v) > 0 {
			settings[k] = v[0]
		}
	}
	return settings, nil
}

// isIPOnly 判定 URL host 段是否只有 IP/主机名（无端口）。口径与 pgx 的
// parseURLSettings 一致：纯 IPv6 字面量必须带 []，含 ':' 的其余形态走
// net.SplitHostPort 拆端口。
func isIPOnly(host string) bool {
	return net.ParseIP(strings.Trim(host, "[]")) != nil || !strings.Contains(host, ":")
}

// parseKeywordSettings 解析 libpq keyword/value 形态的 DSN。
// 扫描口径对齐 pgx 的 parseKeywordValueSettings（引号值、反斜杠转义），
// 但只保留 host/port 两项——其余键由驱动解析，本入口不重复实现。
func parseKeywordSettings(dsn string) (map[string]string, error) {
	settings := make(map[string]string)
	s := strings.TrimLeft(dsn, " \t\n\r\v\f")
	for len(s) > 0 {
		eq := strings.IndexRune(s, '=')
		if eq < 0 {
			return nil, errors.New("invalid keyword/value")
		}
		key := strings.Trim(s[:eq], " \t\n\r\v\f")
		s = strings.TrimLeft(s[eq+1:], " \t\n\r\v\f")

		var val string
		switch {
		case len(s) == 0:
			// 键后无值：pgx 按空值处理。
		case s[0] != '\'':
			end := 0
			for end < len(s) && !isASCIIWhitespace(s[end]) {
				if s[end] == '\\' {
					end++
					if end == len(s) {
						return nil, errors.New("invalid backslash")
					}
				}
				end++
			}
			val = unescapeKeywordValue(s[:end])
			s = strings.TrimLeft(s[end:], " \t\n\r\v\f")
		default:
			s = s[1:]
			end := 0
			for end < len(s) && s[end] != '\'' {
				if s[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(s) {
				return nil, errors.New("unterminated quoted string in connection info string")
			}
			val = unescapeKeywordValue(s[:end])
			s = strings.TrimLeft(s[end+1:], " \t\n\r\v\f")
		}

		if key == "" {
			return nil, errors.New("invalid keyword/value")
		}
		if key == "host" || key == "port" {
			settings[key] = val
		}
	}
	return settings, nil
}

// isASCIIWhitespace 判定 keyword/value 词法里的空白（与 pgx 的 asciiSpace 一致）。
func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// unescapeKeywordValue 还原 keyword/value 值里的反斜杠转义（与 pgx 同款）。
func unescapeKeywordValue(v string) string {
	v = strings.ReplaceAll(v, `\\`, `\`)
	return strings.ReplaceAll(v, `\'`, `'`)
}
