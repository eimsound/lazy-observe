using System.Text;

namespace LazyObserve;

// OTLP uses varints, length-delimited messages and little-endian fixed-width values.
internal sealed class Proto
{
    private readonly MemoryStream stream = new();

    internal byte[] Finish() => stream.ToArray();

    private void Varint(int value)
    {
        while (value >= 128)
        {
            stream.WriteByte((byte)((value & 127) | 128));
            value >>= 7;
        }
        stream.WriteByte((byte)value);
    }

    internal void Integer(int field, int value)
    {
        Varint(field << 3);
        Varint(value);
    }

    internal void Fixed(int field, long bits)
    {
        Varint(field << 3 | 1);
        Raw(bits);
    }

    internal void Raw(long bits)
    {
        Span<byte> buffer = stackalloc byte[8];
        System.Buffers.Binary.BinaryPrimitives.WriteInt64LittleEndian(buffer, bits);
        stream.Write(buffer);
    }

    internal void Bytes(int field, byte[] bytes)
    {
        Varint(field << 3 | 2);
        Varint(bytes.Length);
        stream.Write(bytes);
    }

    internal void Text(int field, string value) => Bytes(field, Encoding.UTF8.GetBytes(value));

    internal void Message(int field, Action<Proto> write)
    {
        var child = new Proto();
        write(child);
        Bytes(field, child.Finish());
    }

    internal void Attribute(int field, string key, string value) => Message(field, pair =>
    {
        pair.Text(1, key);
        pair.Message(2, any => any.Text(1, value));
    });
}
