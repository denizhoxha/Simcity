// swift-tools-version:5.9
import PackageDescription

let package = Package(
    name: "CorridorUI",
    platforms: [.macOS(.v14)],
    dependencies: [
        .package(url: "https://github.com/EmergeTools/Pow", from: "1.0.0"),
        .package(url: "https://github.com/airbnb/lottie-spm", from: "4.5.0"),
    ],
    targets: [
        .executableTarget(
            name: "CorridorUI",
            dependencies: [
                .product(name: "Pow", package: "Pow"),
                .product(name: "Lottie", package: "lottie-spm"),
            ],
            path: "Sources/CorridorUI")
    ]
)
