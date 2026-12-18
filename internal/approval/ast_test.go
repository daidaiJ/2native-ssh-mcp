package approval

import (
	"strings"
	"testing"
)

func TestASTClassifierRegressionMatrix(t *testing.T) {
	cases := []struct {
		cmd         string
		destructive bool
		risk        Risk
		category    string
		similar     bool
		scope       string
	}{
		// Quoting and comments must not be misread as command separators.
		{cmd: `echo "a && rm -rf /"`, destructive: false, risk: RiskReadonly},
		{cmd: `printf '%s\n' 'rm -rf /'`, destructive: false, risk: RiskReadonly},
		{cmd: `grep -rn "foo; rm -rf /" /etc`, destructive: false, risk: RiskReadonly},
		{cmd: "echo hi # rm -rf /", destructive: false, risk: RiskReadonly},
		{cmd: "cat <<'EOF'\nrm -rf /\nEOF", destructive: false, risk: RiskReadonly},
		{cmd: `git commit -m "drop; rm -rf /"`, destructive: false},
		// Wrappers unwrap structurally.
		{cmd: `sh -c 'rm -rf /'`, destructive: true, risk: RiskCritical, category: "delete"},
		{cmd: `bash -c 'rm -rf /etc'`, destructive: true, risk: RiskCritical, category: "delete"},
		{cmd: `sudo -u root rm -rf /`, destructive: true, risk: RiskCritical, category: "delete"},
		{cmd: `env FOO=bar rm -rf /`, destructive: true, risk: RiskCritical, category: "delete"},
		{cmd: `xargs -I{} rm {}`, destructive: true, risk: RiskHigh, category: "delete"},
		{cmd: `find / -delete`, destructive: true, risk: RiskHigh, category: "delete"},
		{cmd: `find /tmp/x -exec rm -rf / \;`, destructive: true, risk: RiskCritical, category: "delete"},
		{cmd: `git clean -fdx`, destructive: true, risk: RiskHigh},
		{cmd: `truncate -s 0 /etc/passwd`, destructive: true, risk: RiskCritical, category: "delete"},
		{cmd: `python3 -c 'import os; os.remove("/x")'`, destructive: true, risk: RiskUnknown, category: "dynamic-code"},
		{cmd: `echo rm | sh`, destructive: true, risk: RiskUnknown},
		{cmd: `cat script.sh | bash`, destructive: true, risk: RiskUnknown},
		{cmd: `bash script.sh`, destructive: true, risk: RiskUnknown},
		{cmd: `eval "rm -rf /"`, destructive: true, risk: RiskCritical},
		{cmd: `su -c 'rm -rf /' root`, destructive: true, risk: RiskCritical},
		{cmd: `sudo env FOO=1 sh -c 'rm -rf /tmp/x'`, destructive: true, risk: RiskMedium, category: "delete", similar: true, scope: "/tmp/x"},
		{cmd: `command rm -rf /`, destructive: true, risk: RiskCritical},
		{cmd: `timeout 5 rm -rf /tmp/x`, destructive: true, risk: RiskMedium, similar: true, scope: "/tmp/x"},
		{cmd: `nohup rm -rf /`, destructive: true, risk: RiskCritical},
		{cmd: `rm -rf /tmp/build/nested/`, destructive: true, risk: RiskMedium, category: "delete", similar: true, scope: "/tmp/build/nested"},
		{cmd: `rm -rf /tmp/build/a /tmp/build/b`, destructive: true, risk: RiskMedium, similar: true, scope: "/tmp/build"},
		{cmd: `rm -rf /tmp/build /tmp/cache`, destructive: true, risk: RiskHigh, similar: false},
		{cmd: `rm -rf /tmp/../etc`, destructive: true, risk: RiskCritical},
		{cmd: `rm -rf /*`, destructive: true, risk: RiskCritical},
		{cmd: `rm -rf ~`, destructive: true, risk: RiskCritical},
		{cmd: `rm -f relative.txt`, destructive: true, risk: RiskHigh, similar: false},
		{cmd: `rm -rf /opt/data`, destructive: true, risk: RiskHigh, similar: false},
		{cmd: `python3 script.py`, destructive: false, risk: RiskLow},
		{cmd: `systemctl restart nginx`, destructive: true, risk: RiskMedium, category: "service", similar: true, scope: "nginx"},
		{cmd: `service nginx restart`, destructive: true, risk: RiskMedium, category: "service", similar: true, scope: "nginx"},
		{cmd: `systemctl enable nginx`, destructive: true, risk: RiskMedium, category: "service", similar: false},
		{cmd: `systemctl reboot`, destructive: true, risk: RiskCritical, category: "host"},
		{cmd: `echo x > /etc/passwd`, destructive: true, risk: RiskHigh, category: "redirect"},
		{cmd: `echo key >> ~/.ssh/authorized_keys`, destructive: true, risk: RiskHigh, category: "redirect"},
		{cmd: `dd if=/dev/zero of=/dev/sda`, destructive: true, risk: RiskCritical, category: "disk"},
		{cmd: `dd if=/dev/zero of=disk.img bs=1M count=10`, destructive: false, risk: RiskLow},
		{cmd: `chmod -R 775 /srv/app`, destructive: true, risk: RiskHigh, category: "permissions"},
		{cmd: `chown www-data /var/www/index.html`, destructive: false, risk: RiskLow},
		{cmd: `sed -i 's/a/b/' /etc/hosts`, destructive: true, risk: RiskHigh, category: "system-write"},
		{cmd: `tee /etc/hosts`, destructive: true, risk: RiskHigh},
		{cmd: `git push --force origin main`, destructive: true},
		{cmd: `git push origin main`, destructive: false},
		{cmd: `mysqldump db > backup.sql`, destructive: true, risk: RiskUnknown},
		{cmd: `echo x | python3 -c 'import os; os.system("rm -rf /")'`, destructive: true, risk: RiskUnknown},
		{cmd: `awk 'BEGIN{system("rm -rf /")}'`, destructive: true, risk: RiskUnknown},
		{cmd: `echo $(rm -rf /)`, destructive: true, risk: RiskCritical},
		{cmd: "echo `rm -rf /`", destructive: true, risk: RiskCritical},
		{cmd: `(cd /tmp && rm -rf /tmp/build)`, destructive: true, risk: RiskMedium, similar: true},
		{cmd: `if true; then rm -rf /etc; fi`, destructive: true, risk: RiskCritical},
		{cmd: `for f in a b; do rm -rf "$f"; done`, destructive: true, risk: RiskHigh},
	}
	for _, tc := range cases {
		a := Assess(tc.cmd, nil, nil)
		if a.Destructive() != tc.destructive {
			t.Errorf("Assess(%q) destructive=%v, want %v (assessment %+v)", tc.cmd, a.Destructive(), tc.destructive, a)
			continue
		}
		if tc.risk != "" && a.Risk != tc.risk {
			t.Errorf("Assess(%q) risk=%q, want %q (%+v)", tc.cmd, a.Risk, tc.risk, a)
		}
		if tc.category != "" && a.Category != tc.category {
			t.Errorf("Assess(%q) category=%q, want %q (%+v)", tc.cmd, a.Category, tc.category, a)
		}
		if tc.destructive && tc.risk == RiskMedium && a.Similar != tc.similar {
			t.Errorf("Assess(%q) similar=%v, want %v (%+v)", tc.cmd, a.Similar, tc.similar, a)
		}
		if tc.scope != "" && a.Scope != tc.scope {
			t.Errorf("Assess(%q) scope=%q, want %q (%+v)", tc.cmd, a.Scope, tc.scope, a)
		}
	}
}

func TestASTUserPatternsKeepPriority(t *testing.T) {
	extra := []string{`^terraform\s+destroy\b`}
	a := Assess("terraform destroy -auto-approve", extra, nil)
	if a.Risk != RiskMedium || !a.Similar || a.Scope != "terraform" {
		t.Fatalf("user pattern should raise to medium/similar with command scope, got %+v", a)
	}
	// A user pattern can never lower an already higher built-in risk.
	a = Assess("rm -rf /", extra, nil)
	if a.Risk != RiskCritical || a.Similar {
		t.Fatalf("user pattern must not lower or make similar a critical command, got %+v", a)
	}
	// Exempt wins over built-ins.
	a = Assess("rm -rf /etc", nil, []string{`rm\s+-rf\s+/etc`})
	if a.Destructive() || a.Category != "exempt" {
		t.Fatalf("exempt pattern must win, got %+v", a)
	}
}

func TestASTReasonMentionsDynamicCode(t *testing.T) {
	a := Assess("python3 -c 'print(1)'", nil, nil)
	if a.Risk != RiskUnknown || !strings.Contains(a.Reason, "inline code") {
		t.Fatalf("dynamic interpreter code must be unknown with an explanatory reason, got %+v", a)
	}
}
