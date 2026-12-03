#![allow(dead_code, clippy::collapsible_if)]

mod api;
mod browser_assets;
mod cache;
mod cli;
mod config;
mod fnos_api;
mod html;
mod http_proxy;
mod mcp;
mod password;
mod portprobe;
mod qbt_client;
mod qbt_config;
mod state;
mod unix_server;
mod update;
mod websocket;

use std::{
    io::{self, Read},
    path::PathBuf,
};

use anyhow::{Result, bail};
use tokio::sync::watch;

use crate::{cli::Command, config::RuntimeConfig, state::AppState, update::UpdateManager};

#[tokio::main]
async fn main() {
    if let Err(error) = run().await {
        eprintln!("error: {error:#}");
        std::process::exit(1);
    }
}

async fn run() -> Result<()> {
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env()
                .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info")),
        )
        .with_target(false)
        .init();

    let command = cli::parse(std::env::args().skip(1).collect())?;
    match command {
        Command::Help => {
            print!("{}", cli::help());
            Ok(())
        }
        Command::Version => {
            println!("qbittorrent-gateway {}", env!("CARGO_PKG_VERSION"));
            Ok(())
        }
        Command::PasswordHash => {
            let mut password = String::new();
            io::stdin().read_to_string(&mut password)?;
            let password = password.trim_end_matches(['\r', '\n']);
            if password.is_empty() {
                bail!("password is empty");
            }
            println!("{}", password::generate_hash(password));
            Ok(())
        }
        Command::PasswordCheck { password, hash } => {
            if password::verify_password(&password, &hash) {
                println!("OK");
                Ok(())
            } else {
                println!("MISMATCH");
                std::process::exit(1);
            }
        }
        Command::ProbePort { addr, port } => match portprobe::probe(&addr, port) {
            Ok(()) => Ok(()),
            Err(error) if error.kind() == std::io::ErrorKind::AddrInUse => std::process::exit(1),
            Err(_) => std::process::exit(2),
        },
        Command::Run {
            socket,
            host,
            port,
            config,
        } => run_gateway(socket, host, port, config).await,
    }
}

async fn run_gateway(
    socket: String,
    host: String,
    port: u16,
    config_path: Option<PathBuf>,
) -> Result<()> {
    let current_version = std::env::var("TRIM_APPVER").unwrap_or_else(|_| "0.0.0".into());
    let current_arch = match std::env::consts::ARCH {
        "aarch64" => "arm64",
        "x86_64" => "amd64",
        other => other,
    }
    .to_string();
    let runtime = RuntimeConfig::from_args(socket, host, port, config_path)?;
    let update = UpdateManager::new(runtime.config_path.clone(), current_version, current_arch);
    let state = AppState::new(runtime, update).await?;
    let mcp_config = state.mcp_config().await;
    tracing::info!(
        enabled = mcp_config.enabled,
        port = ?mcp_config.port,
        allow_dangerous = mcp_config.allow_dangerous,
        "loaded MCP configuration"
    );
    state.reload_mcp(mcp_config).await;

    let mcp_state = state.clone();
    tokio::spawn(async move {
        supervise_mcp(mcp_state).await;
    });

    let shutdown_state = state.clone();
    tokio::spawn(async move {
        wait_for_system_shutdown().await;
        shutdown_state.request_shutdown();
    });

    unix_server::run(state).await
}

async fn supervise_mcp(state: std::sync::Arc<AppState>) {
    let mut receiver = state.mcp_control_rx.clone();
    let mut shutdown = state.shutdown.subscribe();
    let mut current = receiver.borrow().clone();
    tracing::info!(has_config = current.is_some(), "MCP supervisor started");
    loop {
        if *state.shutdown.borrow() {
            break;
        }
        let Some(config) = current.clone() else {
            if receiver.changed().await.is_err() {
                break;
            }
            current = receiver.borrow().clone();
            continue;
        };

        let (stop_tx, stop_rx) = watch::channel(false);
        tracing::info!(
            port = config.port,
            webui_port = config.webui_port,
            "starting MCP server"
        );
        let mut handle = tokio::spawn(mcp::run(config, wait_for_flag(stop_rx)));
        tokio::select! {
            result = &mut handle => {
                match result {
                    Ok(Ok(())) => {},
                    Ok(Err(error)) => tracing::warn!(%error, "MCP server stopped with error"),
                    Err(error) => tracing::warn!(%error, "MCP server task failed"),
                }
                current = None;
            }
            _ = receiver.changed() => {
                current = receiver.borrow().clone();
                let _ = stop_tx.send(true);
                let _ = handle.await;
            }
            _ = shutdown.changed() => {
                let _ = stop_tx.send(true);
                let _ = handle.await;
                break;
            }
        }
    }
}

async fn wait_for_flag(mut receiver: watch::Receiver<bool>) {
    while !*receiver.borrow() {
        if receiver.changed().await.is_err() {
            break;
        }
    }
}

async fn wait_for_system_shutdown() {
    let mut sigterm = match tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
    {
        Ok(signal) => signal,
        Err(_) => return,
    };
    let mut sigint = match tokio::signal::unix::signal(tokio::signal::unix::SignalKind::interrupt())
    {
        Ok(signal) => signal,
        Err(_) => return,
    };
    tokio::select! {
        _ = sigterm.recv() => {},
        _ = sigint.recv() => {},
        _ = tokio::signal::ctrl_c() => {},
    }
}
