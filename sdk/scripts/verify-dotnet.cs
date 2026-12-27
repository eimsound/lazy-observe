using System.IO.Compression;
using System.Xml.Linq;

string directory = args[0], version = args[1];
string[] ids = ["LazyObserve", "LazyObserve.AspNetCore", "LazyObserve.Fuju"];
if (Directory.GetFileSystemEntries(directory).Length != ids.Length)
    throw new InvalidDataException("Expected exactly three NuGet packages");

foreach (var id in ids)
{
    var path = Path.Combine(directory, $"{id}.{version}.nupkg");
    using var archive = ZipFile.OpenRead(path);
    string framework = id == "LazyObserve.Fuju" ? "net11.0" : "net10.0";
    var library = archive.Entries.Single(entry =>
        entry.FullName.StartsWith("lib/", StringComparison.Ordinal) && entry.Name == $"{id}.dll");
    if (library.FullName != $"lib/{framework}/{id}.dll")
        throw new InvalidDataException($"Expected {id} targeting {framework}, found {library.FullName}");
    var manifest = archive.Entries.Single(entry => entry.FullName.EndsWith(".nuspec"));
    using var stream = manifest.Open();
    var package = XElement.Load(stream);
    var ns = package.Name.Namespace;
    var metadata = package.Elements(ns + "metadata").Single();
    if (manifest.FullName != $"{id}.nuspec" ||
        metadata.Elements(ns + "id").Single().Value != id ||
        metadata.Elements(ns + "version").Single().Value != version)
        throw new InvalidDataException($"Unexpected package identity in {path}");

    if (id != "LazyObserve")
    {
        var groups = metadata.Elements(ns + "dependencies").Single().Elements(ns + "group").ToArray();
        if (groups.Length == 0 || groups.Any(group => group.Elements(ns + "dependency")
            .Single(dep => (string?)dep.Attribute("id") == "LazyObserve")
            .Attribute("version")?.Value != version))
            throw new InvalidDataException($"Expected LazyObserve {version} dependency in {path}");
    }
    Console.WriteLine($"Verified {id}.{version}.nupkg ({framework})");
}
