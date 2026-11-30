#!/bin/sh
# Downloads Ubuntu's Unbound package and the libraries it needs into a
# directory, without root, and writes wrappers for unbound and
# unbound-checkconf to <dir>/bin. Add that directory to PATH to run the
# real-Unbound checks in the tests. A binary outside /usr/sbin is not
# confined by Ubuntu's AppArmor profile for Unbound.
#
# Usage: scripts/fetch-unbound.sh [dir]   (default: .cache/unbound)
set -eu
dir=$(mkdir -p "${1:-.cache/unbound}" && cd "${1:-.cache/unbound}" && pwd)
cd "$dir"
rm -rf debs root bin
mkdir -p debs root bin
# Unbound, and each library it depends on that is not installed.
pkgs=unbound
for dep in $(apt-cache depends --no-recommends --no-suggests unbound | awk '/Depends: lib/ {print $2}'); do
	dpkg-query -W -f='${Status}' "$dep" 2>/dev/null | grep -q 'install ok installed' || pkgs="$pkgs $dep"
done
(cd debs && apt-get download $pkgs >/dev/null)
for deb in debs/*.deb; do dpkg-deb -x "$deb" root; done
libs=$(find "$dir/root" -name '*.so*' -exec dirname {} \; | sort -u | tr '\n' ':')
for tool in unbound unbound-checkconf; do
	cat >"bin/$tool" <<WRAPPER
#!/bin/sh
LD_LIBRARY_PATH="$libs\${LD_LIBRARY_PATH:-}" exec "$dir/root/usr/sbin/$tool" "\$@"
WRAPPER
	chmod +x "bin/$tool"
done
"bin/unbound" -V | head -n 1
echo "$dir/bin"
