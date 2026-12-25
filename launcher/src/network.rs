//! A network of its own for every app: a pair of virtual interfaces, an address and one translated port. See `docs/adr/app-network.md`.

use std::collections::BTreeSet;
use std::fs;
use std::io::Write;
use std::net::Ipv4Addr;
use std::path::Path;
use std::process::{Command, Stdio};

use nix::unistd::Pid;

/// The worker's side of every app network, where apps also find the name server.
pub const GATEWAY: Ipv4Addr = Ipv4Addr::new(198, 18, 0, 1);
const RANGE: &str = "198.18.0.0/16";
const GATEWAY_LINK: &str = "forge-apps";
/// Prefix of the worker's side of the interface pairs. The rules below match it.
const LINK: &str = "fapp";
/// Numbers of apps. The addresses .0.0, .0.1 and .255.255 stay free.
const FIRST: u16 = 2;
const LAST: u16 = u16::MAX - 1;

const RULES: &str = r#"
table inet forge
delete table inet forge
table inet forge {
    map ports {
        type inet_service : ipv4_addr
    }
    chain incoming {
        type nat hook prerouting priority dstnat
        iifname "fapp*" accept
        fib daddr type local dnat ip to tcp dport map @ports
    }
    chain local {
        type nat hook output priority -100
        ip daddr != 127.0.0.0/8 fib daddr type local dnat ip to tcp dport map @ports
    }
    chain outgoing {
        type nat hook postrouting priority srcnat
        ip saddr 198.18.0.0/16 oifname != "fapp*" masquerade
    }
    chain to_worker {
        type filter hook input priority filter
        iifname != "fapp*" accept
        ct state established,related accept
        ip daddr 198.18.0.1 udp dport 53 accept
        ip daddr 198.18.0.1 tcp dport 53 accept
        drop
    }
    chain through_worker {
        type filter hook forward priority filter
        iifname "fapp*" oifname "fapp*" drop
        iifname "fapp*" ip daddr 169.254.0.0/16 drop
        oifname "fapp*" ct state established,related accept
        oifname "fapp*" ct status dnat accept
        oifname "fapp*" drop
    }
}
"#;

/// Hands out the networks of the apps.
pub struct Networks {
    last: u16,
    /// The rules as `nft` lists them, without ports.
    rules: String,
}

/// The network of one app or build command.
pub struct AppNetwork {
    number: u16,
    port: Option<u16>,
    /// Set once the port leads to this app. Only then may this app close it.
    open: bool,
}

/// Runs a tool with the given standard input and returns its output, or the reason why it failed.
fn run(program: &str, arguments: &[&str], input: &str) -> Result<String, String> {
    let fail = |error: std::io::Error| format!("cannot run {program}: {error}");
    let mut child = Command::new(program)
        .args(arguments)
        .env_clear()
        .env("PATH", "/usr/sbin:/usr/bin:/sbin:/bin")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(fail)?;
    // A tool that stops reading has failed, and its status says so.
    let _ = child.stdin.take().map(|mut stdin| stdin.write_all(input.as_bytes()));
    let output = child.wait_with_output().map_err(fail)?;
    if output.status.success() {
        return Ok(String::from_utf8_lossy(&output.stdout).into_owned());
    }
    let reason = String::from_utf8_lossy(&output.stderr);
    Err(format!("{program}: {}", reason.lines().next().unwrap_or("failed without a reason")))
}

/// Reads the table and separates the open ports, each as "port : address", from the rules.
fn table() -> Result<(String, BTreeSet<String>), String> {
    run("nft", &["list", "table", "inet", "forge"], "").map(|listing| split_ports(&listing))
}

fn split_ports(listing: &str) -> (String, BTreeSet<String>) {
    const START: &str = "elements = {";
    if let Some((before, rest)) = listing.split_once(START) {
        if let Some((ports, after)) = rest.split_once('}') {
            let ports = ports.split(',').map(|port| port.trim().to_string()).collect();
            return (format!("{}{}", before.trim_end(), after), ports);
        }
    }
    (listing.into(), BTreeSet::new())
}

fn exists(link: &str) -> bool {
    Path::new("/sys/class/net").join(link).exists()
}

impl Networks {
    /// Prepares the worker's side and replaces what an earlier launcher left.
    pub fn init() -> Result<Self, String> {
        let forwarding = fs::read_to_string("/proc/sys/net/ipv4/ip_forward").map_err(|e| format!("cannot read net.ipv4.ip_forward: {e}"))?;
        if forwarding.trim() != "1" {
            return Err("apps need net.ipv4.ip_forward=1 to reach the network".into());
        }
        for link in fs::read_dir("/sys/class/net").map_err(|e| format!("cannot list interfaces: {e}"))?.flatten() {
            let name = link.file_name().to_string_lossy().into_owned();
            if name.starts_with(LINK) {
                run("ip", &["link", "delete", &name], "")?;
            }
        }
        if !exists(GATEWAY_LINK) {
            run("ip", &["link", "add", GATEWAY_LINK, "type", "dummy"], "")?;
        }
        let setup = format!("address replace {GATEWAY}/32 dev {GATEWAY_LINK}\nlink set {GATEWAY_LINK} up\nroute replace unreachable {RANGE}\n");
        run("ip", &["-batch", "-"], &setup)?;
        run("nft", &["-f", "-"], RULES)?;
        Ok(Self {
            last: FIRST - 1,
            rules: table()?.0,
        })
    }

    /// Puts the rules back if something else on the worker removed or changed them, for example by reloading its own firewall. Without them apps could reach each other. The rules and the open ports arrive in one transaction.
    pub fn restore<'a>(&self, apps: impl Iterator<Item = &'a AppNetwork>) -> Result<bool, String> {
        let open: BTreeSet<String> = apps
            .filter(|app| app.open)
            .filter_map(|app| app.port.map(|port| format!("{port} : {}", app.address())))
            .collect();
        // Fails if the table is gone.
        if table().is_ok_and(|(rules, ports)| rules == self.rules && ports == open) {
            return Ok(false);
        }
        let ports: String = open.iter().map(|port| format!("add element inet forge ports {{ {port} }}\n")).collect();
        run("nft", &["-f", "-"], &format!("{RULES}{ports}"))?;
        Ok(true)
    }

    /// Reserves a network. Numbers are not reused at once, because the kernel removes interfaces with a delay.
    pub fn reserve(&mut self, port: Option<u16>) -> Result<AppNetwork, String> {
        for _ in FIRST..=LAST {
            self.last = if self.last >= LAST { FIRST } else { self.last + 1 };
            if !exists(&format!("{LINK}{}", self.last)) {
                return Ok(AppNetwork {
                    number: self.last,
                    port,
                    open: false,
                });
            }
        }
        Err("no free app address".into())
    }
}

impl AppNetwork {
    pub fn address(&self) -> Ipv4Addr {
        Ipv4Addr::from(u32::from(Ipv4Addr::new(198, 18, 0, 0)) + u32::from(self.number))
    }

    /// Connects the network namespace of a process that waits for it and opens the port. The process then has to call `configure`.
    pub fn connect(&mut self, process: Pid) -> Result<(), String> {
        let (link, address) = (format!("{LINK}{}", self.number), self.address());
        let outside = format!("link add {link} type veth peer name eth0 netns {process}\nlink set {link} up\nroute add {address} dev {link} src {GATEWAY}\n");
        run("ip", &["-batch", "-"], &outside)?;
        if let Some(port) = self.port {
            // Fails if another app has this port.
            run("nft", &["-f", "-"], &format!("add element inet forge ports {{ {port} : {address} }}\n")).map_err(|e| format!("cannot open port {port}: {e}"))?;
            self.open = true;
        }
        Ok(())
    }

    /// Closes the port and removes the interfaces. Repeating it is harmless.
    pub fn disconnect(&mut self) {
        if let (Some(port), true) = (self.port, std::mem::take(&mut self.open)) {
            if let Err(error) = run("nft", &["-f", "-"], &format!("delete element inet forge ports {{ {port} }}\n")) {
                log!("cannot close port {port}: {error}");
            }
        }
        let link = format!("{LINK}{}", self.number);
        if exists(&link) {
            // The kernel may be removing it at the same time.
            if let Err(error) = run("ip", &["link", "delete", &link], "") {
                if exists(&link) {
                    log!("cannot remove {link}: {error}");
                }
            }
        }
    }
}

/// Sets up the app's side. Runs in the new process, because the launcher may not enter its namespace without another capability.
pub fn configure(address: Ipv4Addr) -> Result<(), String> {
    let setup = format!("link set lo up\naddress add {address}/32 dev eth0\nlink set eth0 up\nroute add {GATEWAY} dev eth0 scope link\nroute add default via {GATEWAY} dev eth0\n");
    run("ip", &["-batch", "-"], &setup).map(drop)
}

/// Returns the content of a resolv.conf for apps, or None if they can use the one of the worker.
pub fn resolver(original: &str) -> Option<String> {
    let mut local = false;
    let mut kept = String::new();
    for line in original.lines() {
        let mut words = line.split_whitespace();
        match words.next() {
            Some("nameserver") => local |= words.next().is_some_and(|server| server.starts_with("127.") || server == "::1"),
            Some("search" | "domain" | "options") => kept += &format!("{line}\n"),
            _ => {}
        }
    }
    local.then(|| format!("nameserver {GATEWAY}\n{kept}"))
}

#[cfg(test)]
mod tests {
    use super::{resolver, split_ports, AppNetwork};

    #[test]
    fn numbers_become_addresses() {
        for (number, address) in [(2, "198.18.0.2"), (256, "198.18.1.0"), (65534, "198.18.255.254")] {
            assert_eq!(AppNetwork { number, port: None, open: false }.address().to_string(), address);
        }
    }

    #[test]
    fn separates_the_ports_from_the_rules() {
        let empty = "table inet forge {\n\tmap ports {\n\t\ttype inet_service : ipv4_addr\n\t}\n\n\tchain incoming {\n\t}\n}\n";
        let full = empty.replace(
            "ipv4_addr\n",
            "ipv4_addr\n\t\telements = { 20001 : 198.18.0.2, 20002 : 198.18.0.3,\n\t\t\t     20003 : 198.18.0.4 }\n",
        );
        assert_eq!(split_ports(empty), (empty.to_string(), Default::default()));
        let (rules, ports) = split_ports(&full);
        assert_eq!(rules, empty);
        assert_eq!(ports.into_iter().collect::<Vec<_>>(), ["20001 : 198.18.0.2", "20002 : 198.18.0.3", "20003 : 198.18.0.4"]);
    }

    #[test]
    fn replaces_only_a_local_name_server() {
        assert_eq!(resolver("nameserver 10.0.0.2\nsearch example.test\n"), None);
        assert_eq!(
            resolver("# comment\nnameserver 127.0.0.53\noptions edns0\nsearch example.test\n").as_deref(),
            Some("nameserver 198.18.0.1\noptions edns0\nsearch example.test\n")
        );
    }
}
