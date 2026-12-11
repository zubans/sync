// swift-tools-version:5.10
import PackageDescription

let package = Package(
    name: "SyncRecorder",
    platforms: [.macOS(.v14)],
    products: [
        .executable(name: "SyncRecorder", targets: ["SyncRecorder"]),
        .executable(name: "sync-recorder-cli", targets: ["sync-recorder-cli"]),
        .library(name: "SyncRecorderCore", targets: ["SyncRecorderCore"]),
    ],
    targets: [
        .target(name: "SyncRecorderCore"),
        .executableTarget(name: "SyncRecorder", dependencies: ["SyncRecorderCore"]),
        .executableTarget(name: "sync-recorder-cli", dependencies: ["SyncRecorderCore"]),
        .testTarget(name: "SyncRecorderCoreTests", dependencies: ["SyncRecorderCore"]),
    ]
)
