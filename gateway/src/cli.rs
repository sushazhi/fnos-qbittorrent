use std::path::PathBuf;

use anyhow::{Result, bail};

#[derive(Debug)]
pub enum Command {
    Help,
    Version,
    PasswordHash,
    PasswordCheck {
        password: String,
        hash: String,
    },
    ProbePort {
        addr: String,
        port: u16,
    },
    Run {
        socket: String,
        host: String,
        port: u16,
        config: Option<PathBuf>,
    },
}

pub fn parse(args: Vec<String>) -> Result<Command> {
    if args.is_empty() {
        return Ok(Command::Help);
    }
    match args[0].as_str() {
        "-h" | "--help" | "help" => Ok(Command::Help),
        "-V" | "--version" => Ok(Command::Version),
        "password-hash" => Ok(Command::PasswordHash),
        "password-check" => {
            if args.len() != 3 {
                bail!("usage: qbittorrent-gateway password-check <password> <hash>");
            }
            Ok(Command::PasswordCheck {
                password: args[1].clone(),
                hash: args[2].clone(),
            })
        }
        "probe-port" => {
            if args.len() != 3 {
                bail!("usage: qbittorrent-gateway probe-port <addr> <port>");
            }
            Ok(Command::ProbePort {
                addr: args[1].clone(),
                port: args[2].parse()?,
            })
        }
        "run" => parse_run(&args[1..]),
        _ => parse_run(&args),
    }
}

fn parse_run(args: &[String]) -> Result<Command> {
    if args.len() < 3 || args.len() > 4 {
        bail!("usage: qbittorrent-gateway run <socket> <host> <port> [config]");
    }
    Ok(Command::Run {
        socket: args[0].clone(),
        host: args[1].clone(),
        port: args[2].parse()?,
        config: args.get(3).map(PathBuf::from),
    })
}

pub fn help() -> &'static str {
    "qbittorrent-gateway\n\nUsage:\n  qbittorrent-gateway run <socket> <host> <port> [config]\n  qbittorrent-gateway password-hash\n  qbittorrent-gateway password-check <password> <hash>\n  qbittorrent-gateway probe-port <addr> <port>\n"
}
