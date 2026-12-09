class Lazydir < Formula
  desc "Terminal UI for browsing AGNTCY Directory instances"
  homepage "https://github.com/agntcy/lazydir"
  version "v0.0.3"
  license "Apache-2.0"
  version_scheme 1

  url "https://github.com/agntcy/lazydir/releases/download/#{version}"

  on_macos do
      if Hardware::CPU.arm? && Hardware::CPU.is_64_bit?
          url "#{url}/lazydir-darwin-arm64"
          sha256 "ea3d0eeab15a0be492a1d13ad4041000da2e16420b212fdd9c95ca6abb9abbcb"

          def install
              bin.install "lazydir-darwin-arm64" => "lazydir"
              system "chmod", "+x", bin/"lazydir"
          end
      end

      if Hardware::CPU.intel? && Hardware::CPU.is_64_bit?
          url "#{url}/lazydir-darwin-amd64"
          sha256 "33584c1c3080c70d2d6041a6b26b2ea17bb1732696bd6a806d8fbb8c13604e6f"

          def install
              bin.install "lazydir-darwin-amd64" => "lazydir"
              system "chmod", "+x", bin/"lazydir"
          end
      end
  end

  on_linux do
      if Hardware::CPU.arm? && Hardware::CPU.is_64_bit?
          url "#{url}/lazydir-linux-arm64"
          sha256 "2cba2655340647ab9da529ad1af484f29631ce155ea174fc5ff188fafbca4a75"

          def install
              bin.install "lazydir-linux-arm64" => "lazydir"
              system "chmod", "+x", bin/"lazydir"
          end
      end

      if Hardware::CPU.intel? && Hardware::CPU.is_64_bit?
          url "#{url}/lazydir-linux-amd64"
          sha256 "3fb85e8dc5c71a6d1e500718728bcb017ced1739004f05f25afb8a99a0504adc"

          def install
              bin.install "lazydir-linux-amd64" => "lazydir"
              system "chmod", "+x", bin/"lazydir"
          end
      end
  end
end
