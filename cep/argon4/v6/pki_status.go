package v6

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cep/argon4/cert"
)

// Пороги уведомлений. Значения по умолчанию выведены из сроков PKI:
// CRL 7 дней с ежедневным обновлением, клиент 30 дней с продлением за 7 дней,
// узел 90 дней, промежуточный CA 180 дней, корень 365 дней.
type Thresholds struct {
	CRLWarn, CRLCrit                   time.Duration
	NodeWarn, NodeCrit                 time.Duration
	IntermediateWarn, IntermediateCrit time.Duration
	RootWarn, RootCrit                 time.Duration
	// Клиент, не продлившийся за ClientStale до окончания, вероятно, не может продлиться сам.
	ClientStale time.Duration
	// Операция обслуживания (обновление CRL, резервная копия) без успеха дольше OpMaxAge.
	OpMaxAge time.Duration
}

func DefaultThresholds() Thresholds {
	day := 24 * time.Hour
	return Thresholds{
		CRLWarn: 4 * day, CRLCrit: 2 * day,
		NodeWarn: 21 * day, NodeCrit: 7 * day,
		IntermediateWarn: 60 * day, IntermediateCrit: 35 * day,
		RootWarn: 120 * day, RootCrit: 60 * day,
		ClientStale: 3 * day,
		OpMaxAge:    36 * time.Hour,
	}
}

const (
	LevelOK       = "ok"
	LevelWarning  = "warning"
	LevelCritical = "critical"
)

type StatusItem struct {
	Name     string
	Level    string
	NotAfter int64 `json:",omitempty"`
	Message  string
}

type PKIStatus struct {
	CheckedAt int64
	Level     string
	Items     []StatusItem
}

// OpStatus пишут скрипты обслуживания в <state>/.ops/<имя>.json.
type OpStatus struct {
	At      int64  `json:"at"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

func levelRank(level string) int {
	switch level {
	case LevelCritical:
		return 2
	case LevelWarning:
		return 1
	}
	return 0
}

func (s *PKIStatus) add(name, level, message string, notAfter int64) {
	s.Items = append(s.Items, StatusItem{Name: name, Level: level, NotAfter: notAfter, Message: message})
	if levelRank(level) > levelRank(s.Level) {
		s.Level = level
	}
}

func (s *PKIStatus) expiry(name string, notAfter int64, warn, crit time.Duration, now time.Time) {
	left := time.Unix(notAfter, 0).Sub(now)
	switch {
	case left <= 0:
		s.add(name, LevelCritical, "истёк", notAfter)
	case left <= crit:
		s.add(name, LevelCritical, "осталось "+roundDuration(left), notAfter)
	case left <= warn:
		s.add(name, LevelWarning, "осталось "+roundDuration(left), notAfter)
	default:
		s.add(name, LevelOK, "осталось "+roundDuration(left), notAfter)
	}
}

func roundDuration(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%d д", int(d/(24*time.Hour)))
	}
	return d.Round(time.Minute).String()
}

// ExitCode — 0 ok, 1 warning, 2 critical (как у плагинов мониторинга).
func (s PKIStatus) ExitCode() int { return levelRank(s.Level) }

// InspectPKI не требует пароля и не читает зашифрованные ключи CA.
func InspectPKI(dir string, th Thresholds, now time.Time) PKIStatus {
	s := PKIStatus{CheckedAt: now.Unix(), Level: LevelOK}
	var b Bundle
	if e := ReadPrivateJSON(filepath.Join(dir, "runtime", "bundle.json"), &b); e != nil {
		s.add("bundle", LevelCritical, "runtime/bundle.json: "+e.Error(), 0)
		return s
	}
	if e := b.Trust.Validate(now); e != nil {
		s.add("trust", LevelCritical, "цепочка доверия не проходит проверку: "+e.Error(), 0)
	}
	s.expiry("root", b.Trust.Root.NotAfter, th.RootWarn, th.RootCrit, now)
	s.expiry("intermediate", b.Trust.Intermediate.NotAfter, th.IntermediateWarn, th.IntermediateCrit, now)
	s.expiry("crl", b.Trust.CRL.NotAfter, th.CRLWarn, th.CRLCrit, now)
	s.expiry("node", b.Node.NotAfter, th.NodeWarn, th.NodeCrit, now)
	if e := b.Trust.VerifyLeaf(b.Node, cert.Node, now); e != nil {
		s.add("node-certificate", LevelCritical, "сертификат узла не проходит проверку: "+e.Error(), b.Node.NotAfter)
	}
	var node DiskIdentity
	if e := ReadPrivateJSON(filepath.Join(dir, "runtime", "node.json"), &node); e != nil {
		s.add("runtime", LevelCritical, "runtime/node.json: "+e.Error(), 0)
	} else if e = runtimeConsistent(b, node); e != nil {
		s.add("runtime", LevelCritical, e.Error(), 0)
	} else {
		s.add("runtime", LevelOK, "ключ и сертификат узла соответствуют bundle", 0)
	}
	var published Bundle
	switch e := ReadPrivateJSON(filepath.Join(dir, "issuer-public", "bundle.json"), &published); {
	case os.IsNotExist(e):
	case e != nil:
		s.add("issuer-public", LevelCritical, "issuer-public/bundle.json: "+e.Error(), 0)
	case !sameTrustAnchor(published.Trust, b.Trust) || published.Node.ID != b.Node.ID || !bytes.Equal(published.Node.Public, b.Node.Public) || published.Trust.Intermediate.ID != b.Trust.Intermediate.ID:
		s.add("issuer-public", LevelCritical, "публичная копия CA не соответствует runtime", 0)
	case published.Trust.CRL.NotBefore != b.Trust.CRL.NotBefore:
		s.add("issuer-public", LevelWarning, "CRL публичной копии CA отличается от runtime", published.Trust.CRL.NotAfter)
	default:
		s.add("issuer-public", LevelOK, "совпадает с runtime", 0)
	}
	inspectClients(&s, dir, b.Trust, th, now)
	inspectOps(&s, dir, th, now)
	return s
}

func sameTrustAnchor(a, b cert.Trust) bool {
	return a.Root.ID == b.Root.ID && bytes.Equal(a.Root.Public, b.Root.Public)
}

func runtimeConsistent(b Bundle, node DiskIdentity) error {
	identity, e := node.NodeIdentity()
	if e != nil {
		return fmt.Errorf("ключ узла не читается: %w", e)
	}
	public := append(identity.X25519.PublicKey().Bytes(), identity.KEM.EncapsulationKey().Bytes()...)
	if !bytes.Equal(public, b.Node.Public) || node.Certificate.ID != b.Node.ID || !bytes.Equal(node.Certificate.Public, b.Node.Public) {
		return fmt.Errorf("runtime несогласован: ключ узла не соответствует сертификату bundle")
	}
	return nil
}

// Журналы выдачи хранят последний сертификат клиента. Клиент продлевается сам
// за 7 дней; если до окончания меньше ClientStale, продление, вероятно, не работает.
func inspectClients(s *PKIStatus, dir string, trust cert.Trust, th Thresholds, now time.Time) {
	latest := map[[16]byte]cert.Certificate{}
	for _, sub := range []string{"issued", "enrollments"} {
		entries, _ := os.ReadDir(filepath.Join(dir, sub))
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "trust.json" {
				continue
			}
			var c cert.Certificate
			if ReadPrivateJSON(filepath.Join(dir, sub, entry.Name()), &c) != nil || c.Kind != cert.Client {
				continue
			}
			if old, ok := latest[c.ID]; !ok || c.NotAfter > old.NotAfter {
				latest[c.ID] = c
			}
		}
	}
	var stale, foreign []string
	active := 0
	for id, c := range latest {
		if trust.Revoked(id) || c.NotAfter <= now.Unix() {
			continue
		}
		active++
		if c.Issuer != trust.Intermediate.ID {
			foreign = append(foreign, fmtID(id))
		}
		if time.Unix(c.NotAfter, 0).Sub(now) <= th.ClientStale {
			stale = append(stale, fmtID(id))
		}
	}
	sort.Strings(stale)
	sort.Strings(foreign)
	if len(foreign) > 0 {
		s.add("clients-issuer", LevelCritical, fmt.Sprintf("выпущены не текущим промежуточным CA: %d (%s)", len(foreign), strings.Join(foreign[:min(len(foreign), 10)], ", ")), 0)
	}
	if len(stale) == 0 {
		s.add("clients", LevelOK, fmt.Sprintf("действующих в журнале: %d", active), 0)
		return
	}
	shown := stale
	if len(shown) > 10 {
		shown = shown[:10]
	}
	s.add("clients", LevelWarning, fmt.Sprintf("не продлились вовремя: %d из %d (%s)", len(stale), active, strings.Join(shown, ", ")), 0)
}

func inspectOps(s *PKIStatus, dir string, th Thresholds, now time.Time) {
	for _, name := range []string{"crl-refresh", "backup"} {
		raw, e := os.ReadFile(filepath.Join(dir, ".ops", name+".json"))
		if os.IsNotExist(e) {
			s.add("op:"+name, LevelWarning, "нет сведений о выполнении", 0)
			continue
		}
		var op OpStatus
		if e != nil || len(raw) > 4096 || json.Unmarshal(raw, &op) != nil {
			s.add("op:"+name, LevelCritical, "файл состояния повреждён", 0)
			continue
		}
		age := now.Sub(time.Unix(op.At, 0))
		switch {
		case !op.OK:
			s.add("op:"+name, LevelCritical, "последний запуск завершился ошибкой: "+op.Message, 0)
		case age > th.OpMaxAge:
			s.add("op:"+name, LevelWarning, "нет успешного запуска "+roundDuration(age), 0)
		default:
			s.add("op:"+name, LevelOK, "успешно "+roundDuration(age)+" назад", 0)
		}
	}
}
